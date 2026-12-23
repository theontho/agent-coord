package meter

// Thin read-only client for agent-coord's local Unix/TCP IPC socket and its
// on-disk history.jsonl / jobs/*.jsonl files. Keeps agent-meter, agent-quota,
// and agent-top decoupled from the compute scheduler.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

type exitError struct {
	msg     string
	code    int
	service bool
}

func (e *exitError) Error() string { return e.msg }

func fail(format string, args ...any) *exitError {
	return &exitError{msg: fmt.Sprintf(format, args...), code: 1}
}

// Alert mirrors agent-coord's stall/alert JSON structure.
type Alert struct {
	Kind    string  `json:"kind"`
	Subject string  `json:"subject"`
	Detail  string  `json:"detail"`
	Since   float64 `json:"since"`
	Raised  float64 `json:"raised"`
	Agent   string  `json:"agent,omitempty"`
	Lease   string  `json:"lease,omitempty"`
}

// Message mirrors agent-coord's inbox message JSON structure.
type Message struct {
	ID   int     `json:"id"`
	Time float64 `json:"time"`
	From string  `json:"from"`
	To   string  `json:"to"`
	Text string  `json:"text"`
}

const (
	alertIdleQueue = "idle-with-queue"
	alertLongWait  = "long-wait"
	alertFailing   = "failing-unattended"
	alertStalled   = "stalled-lease"
	alertDiskLow   = "disk-low"
)

// callFn calls the local agent-coord daemon; replaceable in tests.
var callFn = callCoord

func callCoord(request map[string]any, socketPath string, retry float64, _ bool) (map[string]any, error) {
	deadline := time.Now().Add(time.Duration(retry * float64(time.Second)))
	for {
		path := socketPath
		if path == "" {
			path = SocketPath
		}
		reply, err := rawCallCoord(request, path)
		if err == nil {
			return reply, nil
		}
		if e, ok := err.(*exitError); ok && e.service {
			return nil, err
		}
		if !time.Now().Before(deadline) {
			return nil, err
		}
		time.Sleep(time.Second)
	}
}

func rawCallCoord(request map[string]any, socketPath string) (map[string]any, error) {
	unreachable := func(err error) error {
		return fail("agent-coord: the service isn't reachable (%v)", err)
	}
	if tok := os.Getenv("AGENT_COORD_SESSION"); tok != "" {
		if _, set := request["session"]; !set {
			cp := make(map[string]any, len(request)+1)
			for k, v := range request {
				cp[k] = v
			}
			cp["session"] = tok
			request = cp
		}
	}
	var conn net.Conn
	var err error
	if windows {
		var endpoint struct {
			Port  json.Number `json:"port"`
			Token string      `json:"token"`
		}
		data, rerr := os.ReadFile(socketPath)
		if rerr != nil {
			return nil, unreachable(rerr)
		}
		if rerr = json.Unmarshal(data, &endpoint); rerr != nil {
			return nil, unreachable(rerr)
		}
		cp := make(map[string]any, len(request)+1)
		for k, v := range request {
			cp[k] = v
		}
		cp["token"] = endpoint.Token
		request = cp
		port, perr := strconv.Atoi(endpoint.Port.String())
		if perr != nil {
			return nil, unreachable(perr)
		}
		conn, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 15*time.Second)
	} else {
		conn, err = net.DialTimeout("unix", socketPath, 15*time.Second)
	}
	if err != nil {
		return nil, unreachable(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	payload, err := marshal(request)
	if err != nil {
		return nil, unreachable(err)
	}
	if _, err = conn.Write(append(payload, '\n')); err != nil {
		return nil, unreachable(err)
	}
	data, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil && err != io.EOF {
		return nil, unreachable(err)
	}
	var rep map[string]any
	if err := json.Unmarshal(data, &rep); err != nil || rep == nil {
		if err == nil {
			err = fmt.Errorf("not an object")
		}
		return nil, fail("agent-coord: no answer from the service (%v)", err)
	}
	if msg, ok := rep["error"]; ok {
		return nil, &exitError{msg: fmt.Sprintf("agent-coord: %v", msg), code: 1, service: true}
	}
	return rep, nil
}

// ---------------------------------------------------------------- On-disk coord history & job records

var (
	readHistoryFn = readHistory
	readJobsFn    = readJobs
)

func isDefaultReadHistoryFn() bool {
	return reflect.ValueOf(readHistoryFn).Pointer() == reflect.ValueOf(readHistory).Pointer()
}

func historyFiles(path string) []string {
	if path == "" {
		path = HistoryFile
	}
	var out []string
	for n := HistoryKeep; n >= 1; n-- {
		for _, ext := range []string{".zst", ".gz", ""} {
			cand := fmt.Sprintf("%s.%d%s", path, n, ext)
			if _, err := os.Stat(cand); err == nil {
				out = append(out, cand)
				break
			}
		}
	}
	if _, err := os.Stat(path); err == nil {
		out = append(out, path)
	}
	return out
}

type historyReadCloser struct {
	io.Reader
	closers []func() error
}

func (h *historyReadCloser) Close() error {
	var firstErr error
	for _, fn := range h.closers {
		if err := fn(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func openHistoryFile(name string) (io.ReadCloser, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasSuffix(name, ".zst"), strings.HasSuffix(name, ".zstd"):
		dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
		if err != nil {
			f.Close()
			return nil, err
		}
		return &historyReadCloser{
			Reader:  dec,
			closers: []func() error{func() error { dec.Close(); return nil }, f.Close},
		}, nil
	case strings.HasSuffix(name, ".gz"):
		gz, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		return &historyReadCloser{
			Reader:  gz,
			closers: []func() error{gz.Close, f.Close},
		}, nil
	default:
		return f, nil
	}
}

func readHistory(since float64, path string) []map[string]any {
	var events []map[string]any
	eachHistoryFiltered(since, path, nil, func(e map[string]any) { events = append(events, e) })
	return events
}

func eachHistoryFiltered(since float64, path string, wantAny [][]byte, fn func(map[string]any)) {
	activePath := path
	if activePath == "" {
		activePath = HistoryFile
	}
	useMtimeSkip := since > 0 && math.Abs(nowFn()-float64(time.Now().Unix())) < 300
	for _, name := range historyFiles(path) {
		if useMtimeSkip && name != activePath {
			if fi, err := os.Stat(name); err == nil && float64(fi.ModTime().Unix())+60 < since {
				continue
			}
		}
		rc, err := openHistoryFile(name)
		if err != nil {
			continue
		}
		r := bufio.NewReaderSize(rc, 64*1024)
		for {
			line, err := r.ReadBytes('\n')
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				want := len(wantAny) == 0
				for _, sub := range wantAny {
					if bytes.Contains(trimmed, sub) {
						want = true
						break
					}
				}
				if want {
					var e map[string]any
					if json.Unmarshal(trimmed, &e) == nil && e != nil && numOr(e, "time", 0) >= since {
						fn(e)
					}
				}
			}
			if err != nil {
				break
			}
		}
		_ = rc.Close()
	}
}

func readJobs(since float64, dir string) []map[string]any {
	if dir == "" {
		dir = filepath.Join(filepath.Dir(StateFile), "jobs")
	}
	month := time.Unix(int64(math.Max(since, 0)), 0).UTC().Format("2006-01")
	paths, _ := filepath.Glob(filepath.Join(dir, "*.jsonl*"))
	sort.Strings(paths)
	var records []map[string]any
	for _, path := range paths {
		name := strings.SplitN(filepath.Base(path), ".", 2)[0]
		if !monthPattern.MatchString(name) || name < month {
			continue
		}
		records = append(records, readJobsFile(path, since)...)
	}
	return records
}

func readJobsFile(path string, since float64) []map[string]any {
	rc, err := openHistoryFile(path)
	if err != nil {
		return nil
	}
	defer rc.Close()
	var records []map[string]any
	scanner := bufio.NewScanner(rc)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var record map[string]any
		if json.Unmarshal(scanner.Bytes(), &record) != nil || record == nil {
			continue
		}
		if numOr(record, "t", 0) >= since {
			records = append(records, record)
		}
	}
	return records
}

func jobsFromHistory(events []map[string]any) []map[string]any {
	var records []map[string]any
	for _, e := range events {
		if e["event"] != "ended" || e["id"] == nil {
			continue
		}
		get := func(key string, def any) any {
			if v, ok := e[key]; ok {
				return v
			}
			return def
		}
		rec := map[string]any{
			"v": 0, "id": e["id"], "t": get("time", 0.0), "as": get("agent", ""),
			"lb": get("label", ""), "c": get("cores", 0.0), "m": get("mem", 0.0),
			"w": get("wait", 0.0), "r": get("run", 0.0),
		}
		for _, kv := range [][2]string{{"io", "io"}, {"reserve", "rs"}, {"held", "hold"}} {
			if truthy(e[kv[0]]) {
				rec[kv[1]] = 1
			}
		}
		if truthy(e["exclusive"]) {
			rec["ex"] = e["exclusive"]
		}
		if truthy(e["locks"]) {
			rec["lk"] = e["locks"]
		}
		if v, ok := e["mem_peak"]; ok {
			rec["mp"] = v
		}
		if v, ok := e["cores_peak"]; ok {
			rec["cp"] = v
		}
		if v, ok := e["cpu_s"]; ok {
			rec["cs"] = v
		}
		if v, ok := e["exit"]; ok {
			rec["ec"] = v
		}
		if v, ok := e["why"]; ok {
			rec["why"] = v
		}
		if v, ok := e["project"]; ok {
			rec["pr"] = v
		}
		if v, ok := e["repo"]; ok {
			rec["rp"] = v
		}
		records = append(records, rec)
	}
	return records
}

func loadCoordJobRecords(since float64) []map[string]any {
	records := readJobsFn(since, "")
	seen := map[string]bool{}
	for _, r := range records {
		seen[str(r["id"])] = true
	}
	var histEvents []map[string]any
	if isDefaultReadHistoryFn() {
		eachHistoryFiltered(since, "", [][]byte{[]byte(`"ended"`), []byte(`"waiting"`)}, func(e map[string]any) {
			histEvents = append(histEvents, e)
		})
	} else {
		histEvents = readHistoryFn(since, "")
	}
	for _, r := range jobsFromHistory(histEvents) {
		if !seen[str(r["id"])] {
			records = append(records, r)
		}
	}
	return records
}
