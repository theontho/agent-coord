package meter

// Pure-stdlib client for bedside daemon Protocol 4 (docs/PROTOCOL.md).
//
// Connects to the local bedside Unix socket (Linux/macOS) or named pipe
// (Windows) with zero external dependencies for on-demand history queries (c -> C).

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	bedsideProtoVersion = uint32(4)
	bedsideMaxRequest   = uint32(1 << 20)  // 1 MiB
	bedsideMaxResponse  = uint32(16 << 20) // 16 MiB
	bedsideMaxBuckets   = uint32(200_000)
)

const (
	bedsideReqHello byte = 'a'
	bedsideReqInfo  byte = 'i'
	bedsideReqQuery byte = 'c'

	bedsideRespChallenge byte = 'A'
	bedsideRespInfo      byte = 'I'
	bedsideRespCompact   byte = 'C'
	bedsideRespErr       byte = 'E'
)

type bedsideConn interface {
	io.ReadWriteCloser
	SetDeadline(t time.Time) error
}

// BedsideInfo holds the host description parsed from a bedside `I` frame.
type BedsideInfo struct {
	Host           string
	OS             string
	Cores          int
	PricePerKWh    float64
	HasPrice       bool
	Currency       string
	BaselineWatts  float64
	PSUEfficiency  float64
	GPUPowerSeries []string
	ServesProcs    bool
	Interval       float64
	Raw            map[string]string
}

// BedsideHistoryBucket is one decoded bucket in real units from a `C` frame.
type BedsideHistoryBucket struct {
	Valid bool    `json:"valid"`
	N     int32   `json:"n,omitempty"`
	Min   float64 `json:"min,omitempty"`
	Avg   float64 `json:"avg,omitempty"`
	Max   float64 `json:"max,omitempty"`
}

// BedsideHistorySeries is one series in a decoded `C` history response.
type BedsideHistorySeries struct {
	Name    string                 `json:"name"`
	Scale   uint32                 `json:"scale"`
	Buckets []BedsideHistoryBucket `json:"buckets"`
}

// BedsideHistory is a decoded `C` response to a history query (`c`).
type BedsideHistory struct {
	Start  int64                  `json:"start"`
	Step   uint32                 `json:"step"`
	NB     uint32                 `json:"nb"`
	Tier   string                 `json:"tier"`
	Series []BedsideHistorySeries `json:"series"`
}

// QueryBedsideHistoryOnce opens a short-lived local Protocol 4 connection to
// fetch host metrics for a completed job window [start, end).
func QueryBedsideHistoryOnce(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
	conn, err := dialBedsideLocal(ctx, socketPath)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	if err := bedsideHandshake(conn); err != nil {
		return nil, err
	}
	if step == 0 {
		step = 1
	}
	if err := writeBedsideFrame(conn, bedsideReqQuery, encodeBedsideQueryReq(start, end, step, metrics)); err != nil {
		return nil, err
	}
	ty, resp, err := readBedsideFrame(conn)
	if err != nil {
		return nil, err
	}
	if ty == bedsideRespErr {
		return nil, fmt.Errorf("bedside error: %s", strings.TrimSpace(string(resp)))
	}
	if ty != bedsideRespCompact {
		return nil, fmt.Errorf("bedside history: unexpected frame %q", ty)
	}
	return decodeBedsideHistory(resp)
}

// ---------------------------------------------------------------- wire codecs

func writeBedsideFrame(w io.Writer, ty byte, payload []byte) error {
	frameLen := uint32(1 + len(payload))
	if frameLen > bedsideMaxRequest {
		return fmt.Errorf("bedside request frame too large: %d", frameLen)
	}
	buf := make([]byte, 5+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], frameLen)
	buf[4] = ty
	copy(buf[5:], payload)
	_, err := w.Write(buf)
	return err
}

func readBedsideFrame(r io.Reader) (byte, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	frameLen := binary.LittleEndian.Uint32(hdr[:])
	if frameLen == 0 || frameLen > bedsideMaxResponse {
		return 0, nil, fmt.Errorf("bedside invalid frame length: %d", frameLen)
	}
	buf := make([]byte, frameLen)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return buf[0], buf[1:], nil
}

func bedsideHandshake(conn bedsideConn) error {
	var ver [4]byte
	binary.LittleEndian.PutUint32(ver[:], bedsideProtoVersion)
	if err := writeBedsideFrame(conn, bedsideReqHello, ver[:]); err != nil {
		return err
	}
	ty, payload, err := readBedsideFrame(conn)
	if err != nil {
		return err
	}
	if ty == bedsideRespErr {
		return fmt.Errorf("bedside hello rejected: %s", strings.TrimSpace(string(payload)))
	}
	if ty != bedsideRespChallenge {
		return fmt.Errorf("bedside hello: unexpected frame %q", ty)
	}
	if len(payload) < 5 {
		if len(payload) >= 1 && payload[0] < 4 {
			return fmt.Errorf("bedside daemon speaks protocol 3; upgrade bedside to 0.4+")
		}
		return errors.New("bedside hello: truncated challenge")
	}
	srvVer := binary.LittleEndian.Uint32(payload[0:4])
	if srvVer != bedsideProtoVersion {
		return fmt.Errorf("bedside protocol mismatch: daemon=%d client=%d", srvVer, bedsideProtoVersion)
	}
	mode := payload[4]
	if mode != 0 {
		return fmt.Errorf("bedside local socket requested auth mode %d", mode)
	}
	return nil
}

func parseBedsideInfo(payload []byte) BedsideInfo {
	info := BedsideInfo{
		Currency:      "$",
		BaselineWatts: 30.0,
		PSUEfficiency: 0.9,
		Interval:      1.0,
		Raw:           map[string]string{},
	}
	seenGPUPower := map[string]bool{}
	for _, line := range strings.Split(string(payload), "\n") {
		line = strings.TrimSuffix(line, "\r")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		info.Raw[k] = v
		switch k {
		case "host":
			info.Host = v
		case "os":
			info.OS = v
		case "cores":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				info.Cores = n
			}
		case "price_per_kwh":
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
				info.PricePerKWh = f
				info.HasPrice = true
			}
		case "currency":
			if strings.TrimSpace(v) != "" {
				info.Currency = strings.TrimSpace(v)
			}
		case "baseline_watts":
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
				info.BaselineWatts = f
			}
		case "psu_efficiency":
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 && f <= 1 {
				info.PSUEfficiency = f
			}
		case "procs":
			if strings.TrimSpace(v) != "" {
				info.ServesProcs = true
			}
		case "interval":
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 {
				info.Interval = f
			}
		default:
			if strings.HasPrefix(k, "gpu_series.") {
				// vendor,usage,mem,memt,power,temp
				parts := strings.Split(v, ",")
				if len(parts) >= 5 {
					pw := strings.TrimSpace(parts[4])
					if pw != "" && !seenGPUPower[pw] {
						seenGPUPower[pw] = true
						info.GPUPowerSeries = append(info.GPUPowerSeries, pw)
					}
				}
			}
		}
	}
	return info
}

func encodeBedsideQueryReq(start, end int64, step uint32, metrics []string) []byte {
	size := 8 + 8 + 4 + 2
	for _, m := range metrics {
		size += 2 + len(m)
	}
	buf := make([]byte, 0, size)
	buf = binary.LittleEndian.AppendUint64(buf, uint64(start))
	buf = binary.LittleEndian.AppendUint64(buf, uint64(end))
	buf = binary.LittleEndian.AppendUint32(buf, step)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(metrics)))
	for _, m := range metrics {
		if len(m) > 65535 {
			m = m[:65535]
		}
		buf = binary.LittleEndian.AppendUint16(buf, uint16(len(m)))
		buf = append(buf, m...)
	}
	return buf
}

type byteReader struct {
	b   []byte
	pos int
}

func (r *byteReader) rest() int { return len(r.b) - r.pos }

func (r *byteReader) take(n int) ([]byte, error) {
	if n < 0 || r.pos+n > len(r.b) {
		return nil, io.ErrUnexpectedEOF
	}
	s := r.b[r.pos : r.pos+n]
	r.pos += n
	return s, nil
}

func (r *byteReader) u16le() (uint16, error) {
	s, err := r.take(2)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint16(s), nil
}

func (r *byteReader) u32le() (uint32, error) {
	s, err := r.take(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(s), nil
}

func (r *byteReader) i64le() (int64, error) {
	s, err := r.take(8)
	if err != nil {
		return 0, err
	}
	return int64(binary.LittleEndian.Uint64(s)), nil
}

func (r *byteReader) str16() (string, error) {
	n, err := r.u16le()
	if err != nil {
		return "", err
	}
	s, err := r.take(int(n))
	if err != nil {
		return "", err
	}
	return string(s), nil
}

func (r *byteReader) varint() (uint64, error) {
	var out uint64
	var shift uint
	for i := 0; i < 10; i++ {
		if r.pos >= len(r.b) {
			return 0, io.ErrUnexpectedEOF
		}
		b := r.b[r.pos]
		r.pos++
		if i == 9 && b > 1 {
			return 0, errors.New("varint overflow")
		}
		out |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return out, nil
		}
		shift += 7
	}
	return 0, errors.New("varint too long")
}

func (r *byteReader) svarint() (int64, error) {
	u, err := r.varint()
	if err != nil {
		return 0, err
	}
	return int64(u>>1) ^ -int64(u&1), nil
}

func decodeBedsideHistory(payload []byte) (*BedsideHistory, error) {
	r := &byteReader{b: payload}
	start, err := r.i64le()
	if err != nil {
		return nil, err
	}
	step, err := r.u32le()
	if err != nil {
		return nil, err
	}
	nb, err := r.u32le()
	if err != nil {
		return nil, err
	}
	if nb > bedsideMaxBuckets {
		return nil, fmt.Errorf("bedside history: too many buckets (%d)", nb)
	}
	tier, err := r.str16()
	if err != nil {
		return nil, err
	}
	ns, err := r.u16le()
	if err != nil {
		return nil, err
	}
	if uint64(ns)*uint64(nb) > uint64(bedsideMaxResponse)/16 {
		return nil, errors.New("bedside history: bucket count exceeds frame bound")
	}
	series := make([]BedsideHistorySeries, 0, ns)
	nbInt := int(nb)
	for sIdx := 0; sIdx < int(ns); sIdx++ {
		name, err := r.str16()
		if err != nil {
			return nil, err
		}
		scale, err := r.u32le()
		if err != nil {
			return nil, err
		}
		bodyLen, err := r.u32le()
		if err != nil {
			return nil, err
		}
		body, err := r.take(int(bodyLen))
		if err != nil {
			return nil, err
		}
		scaleF := float64(scale)
		if scaleF == 0 {
			scaleF = 1
		}
		br := &byteReader{b: body}
		buckets := make([]BedsideHistoryBucket, 0, nbInt)
		var prev int64
		for len(buckets) < nbInt {
			gap, err := br.varint()
			if err != nil {
				return nil, err
			}
			if gap > uint64(nbInt-len(buckets)) {
				return nil, errors.New("bedside history: gap exceeds bucket count")
			}
			for g := uint64(0); g < gap; g++ {
				buckets = append(buckets, BedsideHistoryBucket{})
			}
			if len(buckets) == nbInt {
				break
			}
			n, err := br.varint()
			if err != nil || n == 0 || n > math.MaxInt32 {
				return nil, errors.New("bedside history: invalid bucket sample count")
			}
			dAvg, err := br.svarint()
			if err != nil {
				return nil, err
			}
			avg := prev + dAvg
			if avg < math.MinInt32 || avg > math.MaxInt32 {
				return nil, errors.New("bedside history: avg out of i32 range")
			}
			dMin, err := br.svarint()
			if err != nil {
				return nil, err
			}
			minV := avg - dMin
			if minV < math.MinInt32 || minV > math.MaxInt32 {
				return nil, errors.New("bedside history: min out of i32 range")
			}
			dMax, err := br.svarint()
			if err != nil {
				return nil, err
			}
			maxV := avg + dMax
			if maxV < math.MinInt32 || maxV > math.MaxInt32 {
				return nil, errors.New("bedside history: max out of i32 range")
			}
			prev = avg
			buckets = append(buckets, BedsideHistoryBucket{
				Valid: true,
				N:     int32(n),
				Min:   float64(minV) / scaleF,
				Avg:   float64(avg) / scaleF,
				Max:   float64(maxV) / scaleF,
			})
		}
		if br.rest() != 0 {
			return nil, errors.New("bedside history: trailing bytes in series body")
		}
		series = append(series, BedsideHistorySeries{
			Name:    name,
			Scale:   scale,
			Buckets: buckets,
		})
	}
	return &BedsideHistory{
		Start:  start,
		Step:   step,
		NB:     nb,
		Tier:   tier,
		Series: series,
	}, nil
}
