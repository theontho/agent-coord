package prcoord

// The data directory's format version and the one-time migration that
// rewrites older data files into the current format.
//
// DATA/format.json records the version ({"version": N}). A new data
// directory starts at the current version. A directory with data files but
// an older (or no) version is refused until `pr-coord migrate-data`
// rewrites it; loaders read only the current format.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// dataFormatVersion is the current data format.
//
//	0: written by the Python implementation (no format.json)
//	1: written by the Go implementation (encoding/json layout)
const dataFormatVersion = 1

// A migrationStep rewrites a data directory from version From to From+1.
type migrationStep struct {
	From int
	Desc string
	Run  func(data string, report func(string)) error
}

// migrationSteps are applied in order by migrate-data.
var migrationSteps = []migrationStep{
	{0, "rewrite Python-era JSON files with encoding/json", migrateRewriteJSON},
}

const formatFile = "format.json"

// readDataFormat returns the data directory's version and whether it holds
// any data (a directory with neither is new).
func readDataFormat(data string) (version int, hasData bool, err error) {
	raw, err := os.ReadFile(filepath.Join(data, formatFile))
	if err == nil {
		trimmed := bytes.TrimSpace(raw)
		if bytes.Equal(trimmed, []byte(`{"version":1}`)) {
			return 1, true, nil
		}
		var f struct{ Version int }
		if err := json.Unmarshal(trimmed, &f); err != nil {
			return 0, true, fmt.Errorf("%s: %w", filepath.Join(data, formatFile), err)
		}
		return f.Version, true, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return 0, false, err
	}
	entries, err := os.ReadDir(data)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	for _, e := range entries {
		if e.Name() != "locks" {
			return 0, true, nil
		}
	}
	return 0, false, nil
}

func writeDataFormat(data string, version int) error {
	raw, _ := json.Marshal(map[string]int{"version": version})
	return state.WriteFileAtomic(filepath.Join(data, formatFile), append(raw, '\n'))
}

// checkDataFormat stamps a new data directory with the current version and
// refuses one that needs migrate-data.
func checkDataFormat(project, data string) error {
	version, hasData, err := readDataFormat(data)
	switch {
	case err != nil:
		return err
	case !hasData:
		return writeDataFormat(data, dataFormatVersion)
	case version < dataFormatVersion:
		return fmt.Errorf("%s holds data in format %d; run `pr-coord --project %s migrate-data` once (stop the project's services first)",
			data, version, project)
	case version > dataFormatVersion:
		return fmt.Errorf("%s holds data in format %d, newer than this pr-coord (%d); update pr-coord", data, version, dataFormatVersion)
	}
	return nil
}

// migrateData applies the pending migration steps to the data directory.
func migrateData(data string, report func(string)) error {
	version, hasData, err := readDataFormat(data)
	if err != nil {
		return err
	}
	if !hasData {
		report("no data to migrate")
		return writeDataFormat(data, dataFormatVersion)
	}
	if version > dataFormatVersion {
		return fmt.Errorf("data format %d is newer than this pr-coord (%d)", version, dataFormatVersion)
	}
	for _, step := range migrationSteps {
		if step.From < version {
			continue
		}
		if err := step.Run(data, report); err != nil {
			return fmt.Errorf("migrating from format %d (%s): %w", step.From, step.Desc, err)
		}
		if err := writeDataFormat(data, step.From+1); err != nil {
			return err
		}
		report(fmt.Sprintf("format %d -> %d: %s", step.From, step.From+1, step.Desc))
	}
	return nil
}

// A dataFile is a file (or, with a "DIR/" prefix, a file in one directory
// level) that pr-coord itself writes in the data directory. Owners register
// their files next to the code that writes them (ownDataFiles); migrations
// touch only these, never archives, worktrees, caches or operator files.
type dataFile struct {
	Pattern string // path.Match pattern relative to the data directory, '/'-separated
	Lines   bool   // JSON lines rather than one JSON document
}

var dataFiles []dataFile

// ownDataFiles registers JSON files written by the calling area.
func ownDataFiles(patterns ...string) bool {
	for _, p := range patterns {
		dataFiles = append(dataFiles, dataFile{Pattern: p, Lines: strings.HasSuffix(p, ".jsonl")})
	}
	return true
}

// ownedDataFile reports whether rel ('/'-separated) is a registered file.
func ownedDataFile(rel string) (dataFile, bool) {
	for _, f := range dataFiles {
		if ok, _ := path.Match(f.Pattern, rel); ok {
			return f, true
		}
	}
	return dataFile{}, false
}

// ownedDataDirs lists the directories that hold registered files.
func ownedDataDirs() map[string]bool {
	dirs := map[string]bool{}
	for _, f := range dataFiles {
		if dir, _, ok := strings.Cut(f.Pattern, "/"); ok {
			dirs[dir] = true
		}
	}
	return dirs
}

// dataFilesIn lists the registered files present in data, relative and
// sorted, and the top-level entries it did not look into.
func dataFilesIn(data string) (files []string, skipped []string, err error) {
	entries, err := os.ReadDir(data)
	if err != nil {
		return nil, nil, err
	}
	dirs := ownedDataDirs()
	for _, e := range entries {
		name := e.Name()
		switch {
		case name == formatFile || name == "locks" || name == "logs" || strings.HasSuffix(name, ".lock") || strings.HasPrefix(name, "."):
			// The format record, lock files, logs and temporary files.
			continue
		case e.IsDir() && dirs[name]:
			inner, err := os.ReadDir(filepath.Join(data, name))
			if err != nil {
				return nil, nil, err
			}
			for _, f := range inner {
				rel := name + "/" + f.Name()
				if _, ok := ownedDataFile(rel); ok && f.Type().IsRegular() {
					files = append(files, rel)
				} else if !strings.HasPrefix(f.Name(), ".") {
					skipped = append(skipped, rel)
				}
			}
		case e.Type().IsRegular():
			if _, ok := ownedDataFile(name); ok {
				files = append(files, name)
				continue
			}
			fallthrough
		default:
			if e.IsDir() {
				name += "/"
			}
			skipped = append(skipped, name)
		}
	}
	sort.Strings(files)
	return files, skipped, nil
}

// migrateRewriteJSON re-encodes every registered JSON and JSON-lines file
// (keeping key order), so all of pr-coord's files share the Go layout. Each
// file is replaced atomically and only when its bytes change, so an
// interrupted run can simply be started again.
func migrateRewriteJSON(data string, report func(string)) error {
	files, skipped, err := dataFilesIn(data)
	if err != nil {
		return err
	}
	rewritten := 0
	for _, rel := range files {
		f, _ := ownedDataFile(rel)
		p := filepath.Join(data, filepath.FromSlash(rel))
		var changed bool
		if f.Lines {
			changed, err = rewriteJSONLines(p)
		} else {
			changed, err = rewriteJSONFile(p)
		}
		if err != nil {
			return err
		}
		if changed {
			rewritten++
		}
	}
	report(fmt.Sprintf("rewrote %d of %d pr-coord data files", rewritten, len(files)))
	if len(skipped) > 0 {
		shown := skipped
		if len(shown) > 20 {
			shown = shown[:20]
		}
		more := ""
		if len(skipped) > len(shown) {
			more = fmt.Sprintf(" and %d more", len(skipped)-len(shown))
		}
		report(fmt.Sprintf("skipped %d entries pr-coord does not own: %s%s", len(skipped), strings.Join(shown, ", "), more))
	}
	return nil
}

// rewriteJSONFile re-encodes one JSON document; it reports whether the
// file changed.
func rewriteJSONFile(path string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	out, err := reencodeJSON(raw)
	if err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	var b bytes.Buffer
	if err := json.Indent(&b, out, "", " "); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	return replaceIfChanged(path, raw, b.Bytes())
}

// rewriteJSONLines re-encodes a JSON-lines file; it reports whether the
// file changed.
func rewriteJSONLines(path string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	var b bytes.Buffer
	for i, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		out, err := reencodeJSON([]byte(line))
		if err != nil {
			return false, fmt.Errorf("%s:%d: %w", path, i+1, err)
		}
		b.Write(out)
		b.WriteByte('\n')
	}
	return replaceIfChanged(path, raw, b.Bytes())
}

func replaceIfChanged(path string, old, data []byte) (bool, error) {
	if bytes.Equal(old, data) {
		return false, nil
	}
	return true, state.WriteFileAtomic(path, data)
}

// reencodeJSON re-encodes one JSON value compactly as encoding/json
// writes it, keeping the order of object keys: strings without HTML
// escaping, and numbers with a fraction or exponent as a float64.
func reencodeJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var b bytes.Buffer
	if err := reencodeValue(dec, &b); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("invalid JSON: extra data after the value")
	}
	return b.Bytes(), nil
}

func reencodeValue(dec *json.Decoder, b *bytes.Buffer) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		b.WriteByte(byte(t))
		for first := true; dec.More(); first = false {
			if !first {
				b.WriteByte(',')
			}
			if t == '{' {
				if err := reencodeValue(dec, b); err != nil { // the key
					return err
				}
				b.WriteByte(':')
			}
			if err := reencodeValue(dec, b); err != nil {
				return err
			}
		}
		end, err := dec.Token()
		if err != nil {
			return err
		}
		b.WriteByte(byte(end.(json.Delim)))
		return nil
	case json.Number:
		if !strings.ContainsAny(string(t), ".eE") {
			if n, err := t.Int64(); err == nil {
				b.WriteString(strconv.FormatInt(n, 10))
				return nil
			}
		}
		f, err := t.Float64()
		if err != nil {
			return err
		}
		tok = f
	}
	out, err := state.Marshal(tok)
	if err != nil {
		return err
	}
	b.Write(out)
	return nil
}

// migrateDataMain is the migrate-data command.
func migrateDataMain(args []string) int {
	cl := newCommandLine("migrate-data", "", localDesc("migrate-data"))
	if rest, err := cl.Parse(args); err != nil || len(rest) > 0 {
		if err == nil {
			err = usagef("unexpected arguments")
		}
		return cl.Fail(err)
	}
	release, err := lockFile(filepath.Join(P.Data, "locks", "migrate.lock"), false)
	if err != nil {
		fmt.Fprintf(app.Stderr, "pr-coord migrate-data: %v\n", err)
		return 1
	}
	defer release()
	err = migrateData(P.Data, func(line string) { fmt.Fprintln(app.Stdout, line) })
	if err != nil {
		fmt.Fprintf(app.Stderr, "pr-coord migrate-data: %v\n", err)
		return 1
	}
	fmt.Fprintf(app.Stdout, "%s is at data format %d\n", P.Data, dataFormatVersion)
	return 0
}
