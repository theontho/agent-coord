package meter

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Reading and replacing usage.json. Logs get deleted, so the file can hold
// counts that no rescan brings back: it is never overwritten unless it was
// read, and one that can't be used is kept under another name.

// usageLockWait is how long a scan waits for another process's scan.
var usageLockWait = 30 * time.Second

var errUsageNewer = errors.New("written by a newer agent-coord")

type usageVersionError int

func (e usageVersionError) Error() string { return fmt.Sprintf("format version %d", int(e)) }

var (
	usageColdZstdEncPool = sync.Pool{
		New: func() any {
			enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
			if err != nil {
				return nil
			}
			return enc
		},
	}
	usageColdZstdDecPool = sync.Pool{
		New: func() any {
			dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
			if err != nil {
				return nil
			}
			return dec
		},
	}
)

func getUsageColdZstdEncoder() (*zstd.Encoder, error) {
	if enc, ok := usageColdZstdEncPool.Get().(*zstd.Encoder); ok && enc != nil {
		return enc, nil
	}
	return zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
}

func putUsageColdZstdEncoder(enc *zstd.Encoder) {
	if enc != nil {
		usageColdZstdEncPool.Put(enc)
	}
}

func getUsageColdZstdDecoder() (*zstd.Decoder, error) {
	if dec, ok := usageColdZstdDecPool.Get().(*zstd.Decoder); ok && dec != nil {
		return dec, nil
	}
	return zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
}

func putUsageColdZstdDecoder(dec *zstd.Decoder) {
	if dec != nil {
		usageColdZstdDecPool.Put(dec)
	}
}

// extractUsageJSONVersion reads the top-level "version" integer from a usage
// JSON payload in a single scan without allocating maps or double-unmarshaling.
func extractUsageJSONVersion(data []byte) (int, bool) {
	b := bytes.TrimSpace(data)
	if len(b) < 2 || b[0] != '{' {
		return 0, false
	}
	// O(1) fast path for standard marshaled output: {"version":3,...
	if bytes.HasPrefix(b, []byte(`{"version":`)) {
		i := len(`{"version":`)
		for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
			i++
		}
		neg := false
		if i < len(b) && b[i] == '-' {
			neg = true
			i++
		}
		start := i
		val := 0
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			val = val*10 + int(b[i]-'0')
			i++
			if i-start > 9 {
				break
			}
		}
		if i > start && i < len(b) && (b[i] == ',' || b[i] == '}' || b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
			if neg {
				val = -val
			}
			return val, true
		}
	}
	// General path: scan top-level object fields, skipping non-"version" values at raw byte speed.
	found := false
	ver := 0
	ok := scanJSONObject(b, func(k []byte, s *jsonFilterScanner) bool {
		if string(k) != "version" {
			return false
		}
		f, isNum := s.readFloat64()
		if isNum && f == math.Trunc(f) && f >= -1e9 && f <= 1e9 {
			ver = int(f)
			found = true
		}
		return true
	})
	if !ok {
		return 0, false
	}
	return ver, found
}

// checkUsageJSONVersion validates the top-level "version" field of data in a
// single pass, returning errUsageNewer / usageVersionError without decoding
// incompatible schemas, or a syntax error for damaged JSON.
func checkUsageJSONVersion(data []byte) error {
	ver, ok := extractUsageJSONVersion(data)
	if !ok {
		// Distinguish missing "version" field on valid JSON vs syntax error.
		var head struct {
			Version int `json:"version"`
		}
		if err := json.Unmarshal(data, &head); err != nil {
			return err
		}
		ver = head.Version
	}
	if ver == usageStateVersion {
		return nil
	}
	// Only run full syntax validation on the rare version-mismatch error path so
	// truncated JSON with a mismatched version still reports a syntax error.
	if !json.Valid(data) {
		var head struct {
			Version int `json:"version"`
		}
		if err := json.Unmarshal(data, &head); err != nil {
			return err
		}
	}
	if ver > usageStateVersion {
		return errUsageNewer
	}
	return usageVersionError(ver)
}

// normalizeUsageBuckets canonicalizes bucket provider fields and map keys,
// recovering stripped providers from 5-part keys and merging any duplicate
// legacy/providered keys for the same (TS, Kind, Provider, Model, Repo).
func normalizeUsageBuckets(buckets map[string]*UsageBucket) (map[string]*UsageBucket, bool) {
	if len(buckets) == 0 {
		return buckets, false
	}
	needsNorm := false
	for k, b := range buckets {
		if b == nil || b.Model == "" || b.Repo == "" {
			needsNorm = true
			break
		}
		prov := b.Provider
		if prov == "" {
			prefix := strconv.FormatInt(b.TS, 10) + "|" + b.Kind + "|"
			suffix := "|" + b.Model + "|" + b.Repo
			if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, suffix) && len(k) > len(prefix)+len(suffix) {
				mid := k[len(prefix) : len(k)-len(suffix)]
				if !strings.Contains(mid, "|") {
					needsNorm = true
					break
				}
			}
		} else if normalizeProvider(prov) != prov {
			needsNorm = true
			break
		}
		if b.Kind != "pi" && b.Kind != "opencode" && b.Kind != "dsh" {
			if providerFor(b.Kind, prov, b.Model) != prov {
				needsNorm = true
				break
			}
		}
		if bucketKeyWithProvider(b.TS, b.Kind, prov, b.Model, b.Repo) != k {
			needsNorm = true
			break
		}
	}
	if !needsNorm {
		return buckets, false
	}

	keys := make([]string, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]*UsageBucket, len(buckets))
	changed := false
	for _, k := range keys {
		b := buckets[k]
		if b == nil {
			changed = true
			continue
		}
		cp := *b
		if b.Usage.Cost != nil {
			c := *b.Usage.Cost
			cp.Usage.Cost = &c
		}
		if cp.Model == "" {
			cp.Model = "unknown"
			changed = true
		}
		if cp.Repo == "" {
			cp.Repo = "unknown"
			changed = true
		}
		if cp.Provider == "" {
			prefix := strconv.FormatInt(cp.TS, 10) + "|" + cp.Kind + "|"
			suffix := "|" + cp.Model + "|" + cp.Repo
			if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, suffix) && len(k) > len(prefix)+len(suffix) {
				mid := k[len(prefix) : len(k)-len(suffix)]
				if !strings.Contains(mid, "|") {
					cp.Provider = normalizeProvider(mid)
				}
			}
		} else {
			norm := normalizeProvider(cp.Provider)
			if norm != cp.Provider {
				cp.Provider = norm
				changed = true
			}
		}
		if cp.Kind != "pi" && cp.Kind != "opencode" && cp.Kind != "dsh" {
			p := providerFor(cp.Kind, cp.Provider, cp.Model)
			if p != cp.Provider {
				cp.Provider = p
				changed = true
			}
		}
		canonKey := bucketKeyWithProvider(cp.TS, cp.Kind, cp.Provider, cp.Model, cp.Repo)
		if canonKey != k || cp.Provider != b.Provider {
			changed = true
		}
		if existing := out[canonKey]; existing != nil {
			existing.Usage.Add(cp.Usage)
			changed = true
		} else {
			out[canonKey] = &cp
		}
	}
	return out, changed
}

const (
	// usageColdAgeSec moves immutable 15-minute buckets older than 48h into a
	// separate zstd-compressed file so hot scans don't rewrite years of history.
	usageColdAgeSec = 48 * 3600
	// usageColdRollIntervalSec rolls the cold boundary forward at most every 6h.
	usageColdRollIntervalSec = 6 * 3600

	// Optional rebuildable binary cache beside canonical usage-cold.json.zst.
	// Strictly validated by usage-cold.json.zst's (size, mtimeNS) and silently
	// ignored/rebuilt on any mismatch, corruption, or unknown version.
	usageColdCacheMagic          = "AMCB"
	usageColdCacheVersion        = uint16(2)
	usageColdCacheHeaderSize     = 48
	usageColdCacheFlagNormalized = uint32(1 << 0)
)

type usageColdCacheHeader struct {
	BinVersion   uint16
	StateVersion uint16
	BucketCount  uint32
	Flags        uint32
	MinTS        int64
	MaxTS        int64
	SrcSize      int64
	SrcMtimeNS   int64
}

type usageColdState struct {
	Version    int                     `json:"version"`
	Buckets    map[string]*UsageBucket `json:"buckets"`
	MinTS      int64                   `json:"-"`
	MaxTS      int64                   `json:"-"`
	Normalized bool                    `json:"-"`
}

// usageColdPathForState returns the canonical, authoritative cold archive path
// (usage-cold.json.zst), strictly backwards- and downgrade-compatible with older
// agent-meter binaries.
func usageColdPathForState(statePath string) string {
	if statePath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(statePath), "usage-cold.json.zst")
}

// usageColdCachePathForState returns the path of the optional, rebuildable
// binary read-through cache beside usage-cold.json.zst.
func usageColdCachePathForState(statePath string) string {
	if statePath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(statePath), "usage-cold.bin.zst")
}

func usageColdCachePathForCold(coldPath string) string {
	if coldPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(coldPath), "usage-cold.bin.zst")
}

func parseUsageColdCacheHeader(hdr []byte) (usageColdCacheHeader, bool) {
	if len(hdr) < usageColdCacheHeaderSize || string(hdr[:4]) != usageColdCacheMagic {
		return usageColdCacheHeader{}, false
	}
	h := usageColdCacheHeader{
		BinVersion:   binary.LittleEndian.Uint16(hdr[4:6]),
		StateVersion: binary.LittleEndian.Uint16(hdr[6:8]),
		BucketCount:  binary.LittleEndian.Uint32(hdr[8:12]),
		Flags:        binary.LittleEndian.Uint32(hdr[12:16]),
		MinTS:        int64(binary.LittleEndian.Uint64(hdr[16:24])),
		MaxTS:        int64(binary.LittleEndian.Uint64(hdr[24:32])),
		SrcSize:      int64(binary.LittleEndian.Uint64(hdr[32:40])),
		SrcMtimeNS:   int64(binary.LittleEndian.Uint64(hdr[40:48])),
	}
	if h.BinVersion != usageColdCacheVersion || int(h.StateVersion) != usageStateVersion {
		return usageColdCacheHeader{}, false
	}
	return h, true
}

func peekUsageColdCacheHeader(cachePath string, coldInfo os.FileInfo) (usageColdCacheHeader, bool) {
	if cachePath == "" || coldInfo == nil {
		return usageColdCacheHeader{}, false
	}
	f, err := os.Open(cachePath)
	if err != nil {
		return usageColdCacheHeader{}, false
	}
	defer f.Close()
	var buf [usageColdCacheHeaderSize]byte
	if _, err := io.ReadFull(f, buf[:]); err != nil {
		return usageColdCacheHeader{}, false
	}
	h, ok := parseUsageColdCacheHeader(buf[:])
	if !ok || h.SrcSize != coldInfo.Size() || h.SrcMtimeNS != coldInfo.ModTime().UnixNano() {
		return usageColdCacheHeader{}, false
	}
	return h, true
}

func bucketsAreCanonical(buckets map[string]*UsageBucket) bool {
	for k, b := range buckets {
		if b == nil || b.Model == "" || b.Repo == "" {
			return false
		}
		if b.Provider != "" && normalizeProvider(b.Provider) != b.Provider {
			return false
		}
		if b.Kind != "pi" && b.Kind != "opencode" && b.Kind != "dsh" {
			if providerFor(b.Kind, b.Provider, b.Model) != b.Provider {
				return false
			}
		}
		if bucketKeyWithProvider(b.TS, b.Kind, b.Provider, b.Model, b.Repo) != k {
			return false
		}
	}
	return true
}

// encodeUsageColdState encodes cold buckets into the canonical JSON+zstd format
// (usage-cold.json.zst), 100% compatible with older agent-meter binaries.
func encodeUsageColdState(buckets map[string]*UsageBucket) ([]byte, error) {
	if buckets == nil {
		buckets = map[string]*UsageBucket{}
	}
	raw, err := json.Marshal(usageColdState{
		Version: usageStateVersion,
		Buckets: buckets,
	})
	if err != nil {
		return nil, err
	}
	enc, err := getUsageColdZstdEncoder()
	if err != nil {
		return nil, err
	}
	defer putUsageColdZstdEncoder(enc)
	return enc.EncodeAll(raw, nil), nil
}

// encodeUsageColdCache encodes cold buckets into the optional rebuildable
// interned binary+zstd cache (usage-cold.bin.zst), stamped with the
// authoritative usage-cold.json.zst file's (srcSize, srcMtimeNS).
func encodeUsageColdCache(buckets map[string]*UsageBucket, srcSize, srcMtimeNS int64) ([]byte, error) {
	type coldItem struct {
		key string
		b   *UsageBucket
	}
	items := make([]coldItem, 0, len(buckets))
	var minTS, maxTS int64
	for k, b := range buckets {
		if b == nil {
			continue
		}
		items = append(items, coldItem{key: k, b: b})
		if b.TS > 0 {
			if minTS == 0 || b.TS < minTS {
				minTS = b.TS
			}
			if b.TS > maxTS {
				maxTS = b.TS
			}
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].b.TS != items[j].b.TS {
			return items[i].b.TS < items[j].b.TS
		}
		return items[i].key < items[j].key
	})

	// Build interned string table (index 0 = "").
	strIdx := make(map[string]uint32, 128)
	strTable := make([]string, 1, 128)
	strIdx[""] = 0
	intern := func(s string) uint32 {
		if id, ok := strIdx[s]; ok {
			return id
		}
		id := uint32(len(strTable))
		strTable = append(strTable, s)
		strIdx[s] = id
		return id
	}

	for _, it := range items {
		b := it.b
		intern(b.Kind)
		intern(b.Provider)
		intern(b.Model)
		intern(b.Repo)
		if b.Usage.Est != nil {
			for i := range b.Usage.Est.Parts {
				p := &b.Usage.Est.Parts[i]
				intern(p.Provider)
				intern(p.Model)
			}
		}
	}

	body := make([]byte, 0, 1024+len(items)*36)
	body = binary.AppendUvarint(body, uint64(len(strTable)))
	for i := 1; i < len(strTable); i++ {
		s := strTable[i]
		body = binary.AppendUvarint(body, uint64(len(s)))
		body = append(body, s...)
	}

	var prevTS int64
	for _, it := range items {
		b := it.b
		body = binary.AppendVarint(body, b.TS-prevTS)
		prevTS = b.TS
		body = binary.AppendUvarint(body, uint64(strIdx[b.Kind]))
		body = binary.AppendUvarint(body, uint64(strIdx[b.Provider]))
		body = binary.AppendUvarint(body, uint64(strIdx[b.Model]))
		body = binary.AppendUvarint(body, uint64(strIdx[b.Repo]))

		canonKey := bucketKeyWithProvider(b.TS, b.Kind, b.Provider, b.Model, b.Repo)
		var flags byte
		if b.Usage.Reasoning != 0 {
			flags |= 1 << 0
		}
		if b.Usage.Cost != nil {
			flags |= 1 << 1
		}
		if b.Usage.Est != nil {
			flags |= 1 << 2
			if b.Usage.Est.Fixed != nil {
				flags |= 1 << 3
			}
		}
		if it.key != canonKey {
			flags |= 1 << 4
		}
		body = append(body, flags)

		body = binary.AppendVarint(body, b.Usage.Input)
		body = binary.AppendVarint(body, b.Usage.Output)
		body = binary.AppendVarint(body, b.Usage.CacheRead)
		body = binary.AppendVarint(body, b.Usage.CacheWrite)
		body = binary.AppendVarint(body, b.Usage.Turns)
		if flags&(1<<0) != 0 {
			body = binary.AppendVarint(body, b.Usage.Reasoning)
		}
		if flags&(1<<1) != 0 {
			body = binary.LittleEndian.AppendUint64(body, math.Float64bits(*b.Usage.Cost))
		}
		if flags&(1<<2) != 0 {
			if flags&(1<<3) != 0 {
				body = binary.LittleEndian.AppendUint64(body, math.Float64bits(*b.Usage.Est.Fixed))
			}
			body = binary.AppendUvarint(body, uint64(len(b.Usage.Est.Parts)))
			for i := range b.Usage.Est.Parts {
				p := &b.Usage.Est.Parts[i]
				var pf byte
				if p.Long {
					pf |= 1 << 0
				}
				if p.USOnly {
					pf |= 1 << 1
				}
				if p.Fast {
					pf |= 1 << 2
				}
				if p.CacheWrite5m != 0 {
					pf |= 1 << 3
				}
				if p.CacheWrite1h != 0 {
					pf |= 1 << 4
				}
				if p.WebSearches != 0 {
					pf |= 1 << 5
				}
				body = append(body, pf)
				body = binary.AppendUvarint(body, uint64(strIdx[p.Provider]))
				body = binary.AppendUvarint(body, uint64(strIdx[p.Model]))
				body = binary.AppendVarint(body, p.Input)
				body = binary.AppendVarint(body, p.Output)
				body = binary.AppendVarint(body, p.CacheRead)
				if pf&(1<<3) != 0 {
					body = binary.AppendVarint(body, p.CacheWrite5m)
				}
				if pf&(1<<4) != 0 {
					body = binary.AppendVarint(body, p.CacheWrite1h)
				}
				if pf&(1<<5) != 0 {
					body = binary.AppendVarint(body, p.WebSearches)
				}
			}
		}
		if flags&(1<<4) != 0 {
			body = binary.AppendUvarint(body, uint64(len(it.key)))
			body = append(body, it.key...)
		}
	}

	enc, err := getUsageColdZstdEncoder()
	if err != nil {
		return nil, err
	}
	defer putUsageColdZstdEncoder(enc)

	var hdrFlags uint32
	if bucketsAreCanonical(buckets) {
		hdrFlags |= usageColdCacheFlagNormalized
	}

	out := make([]byte, usageColdCacheHeaderSize, usageColdCacheHeaderSize+len(body)/4+64)
	copy(out[0:4], usageColdCacheMagic)
	binary.LittleEndian.PutUint16(out[4:6], usageColdCacheVersion)
	binary.LittleEndian.PutUint16(out[6:8], uint16(usageStateVersion))
	binary.LittleEndian.PutUint32(out[8:12], uint32(len(items)))
	binary.LittleEndian.PutUint32(out[12:16], hdrFlags)
	binary.LittleEndian.PutUint64(out[16:24], uint64(minTS))
	binary.LittleEndian.PutUint64(out[24:32], uint64(maxTS))
	binary.LittleEndian.PutUint64(out[32:40], uint64(srcSize))
	binary.LittleEndian.PutUint64(out[40:48], uint64(srcMtimeNS))
	out = enc.EncodeAll(body, out)
	return out, nil
}

func decodeUsageColdCache(raw []byte, wantSize, wantMtimeNS int64) (*usageColdState, bool) {
	hdr, ok := parseUsageColdCacheHeader(raw)
	if !ok || hdr.SrcSize != wantSize || hdr.SrcMtimeNS != wantMtimeNS {
		return nil, false
	}

	dec, err := getUsageColdZstdDecoder()
	if err != nil {
		return nil, false
	}
	defer putUsageColdZstdDecoder(dec)
	body, err := dec.DecodeAll(raw[usageColdCacheHeaderSize:], nil)
	if err != nil {
		return nil, false
	}

	pos := 0
	readUvarint := func() (uint64, bool) {
		v, n := binary.Uvarint(body[pos:])
		if n <= 0 {
			return 0, false
		}
		pos += n
		return v, true
	}
	readVarint := func() (int64, bool) {
		v, n := binary.Varint(body[pos:])
		if n <= 0 {
			return 0, false
		}
		pos += n
		return v, true
	}
	readFloat64 := func() (float64, bool) {
		if pos+8 > len(body) {
			return 0, false
		}
		v := math.Float64frombits(binary.LittleEndian.Uint64(body[pos : pos+8]))
		pos += 8
		return v, true
	}

	numStrs, ok := readUvarint()
	if !ok || numStrs == 0 || numStrs > 1<<24 || numStrs-1 > uint64(len(body)-pos) {
		return nil, false
	}
	strTable := make([]string, numStrs)
	for i := uint64(1); i < numStrs; i++ {
		slen, ok := readUvarint()
		if !ok || slen > uint64(len(body)-pos) {
			return nil, false
		}
		strTable[i] = string(body[pos : pos+int(slen)])
		pos += int(slen)
	}
	getStr := func(idx uint64) (string, bool) {
		if idx >= numStrs {
			return "", false
		}
		return strTable[idx], true
	}

	count := int(hdr.BucketCount)
	if count < 0 || count > 20_000_000 || uint64(count)*11 > uint64(len(body)-pos) {
		return nil, false
	}
	slab := make([]UsageBucket, count)
	costSlab := make([]float64, 0, count)
	estSlab := make([]EstimatedCost, 0, count/2+1)
	fixedSlab := make([]float64, 0, count/4+1)
	buckets := make(map[string]*UsageBucket, count)

	var prevTS int64
	for i := 0; i < count; i++ {
		dts, ok := readVarint()
		if !ok {
			return nil, false
		}
		ts := prevTS + dts
		prevTS = ts

		kIdx, ok := readUvarint()
		if !ok {
			return nil, false
		}
		pIdx, ok := readUvarint()
		if !ok {
			return nil, false
		}
		mIdx, ok := readUvarint()
		if !ok {
			return nil, false
		}
		rIdx, ok := readUvarint()
		if !ok {
			return nil, false
		}
		kind, ok := getStr(kIdx)
		if !ok {
			return nil, false
		}
		prov, ok := getStr(pIdx)
		if !ok {
			return nil, false
		}
		model, ok := getStr(mIdx)
		if !ok {
			return nil, false
		}
		repo, ok := getStr(rIdx)
		if !ok {
			return nil, false
		}

		if pos >= len(body) {
			return nil, false
		}
		flags := body[pos]
		pos++

		inTok, ok := readVarint()
		if !ok {
			return nil, false
		}
		outTok, ok := readVarint()
		if !ok {
			return nil, false
		}
		crTok, ok := readVarint()
		if !ok {
			return nil, false
		}
		cwTok, ok := readVarint()
		if !ok {
			return nil, false
		}
		turns, ok := readVarint()
		if !ok {
			return nil, false
		}
		var reason int64
		if flags&(1<<0) != 0 {
			reason, ok = readVarint()
			if !ok {
				return nil, false
			}
		}
		var costPtr *float64
		if flags&(1<<1) != 0 {
			c, ok := readFloat64()
			if !ok {
				return nil, false
			}
			costSlab = append(costSlab, c)
			costPtr = &costSlab[len(costSlab)-1]
		}
		var estPtr *EstimatedCost
		if flags&(1<<2) != 0 {
			var fixedPtr *float64
			if flags&(1<<3) != 0 {
				fv, ok := readFloat64()
				if !ok {
					return nil, false
				}
				fixedSlab = append(fixedSlab, fv)
				fixedPtr = &fixedSlab[len(fixedSlab)-1]
			}
			nParts, ok := readUvarint()
			if !ok || nParts > 10000 {
				return nil, false
			}
			var parts []EstimatePart
			if nParts > 0 {
				parts = make([]EstimatePart, nParts)
				for j := uint64(0); j < nParts; j++ {
					if pos >= len(body) {
						return nil, false
					}
					pf := body[pos]
					pos++
					ppIdx, ok := readUvarint()
					if !ok {
						return nil, false
					}
					pmIdx, ok := readUvarint()
					if !ok {
						return nil, false
					}
					pp, ok := getStr(ppIdx)
					if !ok {
						return nil, false
					}
					pm, ok := getStr(pmIdx)
					if !ok {
						return nil, false
					}
					pIn, ok := readVarint()
					if !ok {
						return nil, false
					}
					pOut, ok := readVarint()
					if !ok {
						return nil, false
					}
					pCR, ok := readVarint()
					if !ok {
						return nil, false
					}
					var pCW5, pCW1, pWeb int64
					if pf&(1<<3) != 0 {
						pCW5, ok = readVarint()
						if !ok {
							return nil, false
						}
					}
					if pf&(1<<4) != 0 {
						pCW1, ok = readVarint()
						if !ok {
							return nil, false
						}
					}
					if pf&(1<<5) != 0 {
						pWeb, ok = readVarint()
						if !ok {
							return nil, false
						}
					}
					parts[j] = EstimatePart{
						Provider:     pp,
						Model:        pm,
						Long:         pf&(1<<0) != 0,
						USOnly:       pf&(1<<1) != 0,
						Fast:         pf&(1<<2) != 0,
						Input:        pIn,
						Output:       pOut,
						CacheRead:    pCR,
						CacheWrite5m: pCW5,
						CacheWrite1h: pCW1,
						WebSearches:  pWeb,
					}
				}
			}
			estSlab = append(estSlab, EstimatedCost{Parts: parts, Fixed: fixedPtr})
			estPtr = &estSlab[len(estSlab)-1]
		}

		var key string
		if flags&(1<<4) != 0 {
			klen, ok := readUvarint()
			if !ok || klen > uint64(len(body)-pos) {
				return nil, false
			}
			key = string(body[pos : pos+int(klen)])
			pos += int(klen)
		} else {
			key = bucketKeyWithProvider(ts, kind, prov, model, repo)
		}

		slab[i] = UsageBucket{
			TS:       ts,
			Kind:     kind,
			Provider: prov,
			Model:    model,
			Repo:     repo,
			Usage: TokenUsage{
				Input:      inTok,
				Output:     outTok,
				CacheRead:  crTok,
				CacheWrite: cwTok,
				Reasoning:  reason,
				Turns:      turns,
				Cost:       costPtr,
				Est:        estPtr,
			},
		}
		buckets[key] = &slab[i]
	}

	if pos != len(body) {
		return nil, false
	}

	return &usageColdState{
		Version:    usageStateVersion,
		Buckets:    buckets,
		MinTS:      hdr.MinTS,
		MaxTS:      hdr.MaxTS,
		Normalized: hdr.Flags&usageColdCacheFlagNormalized != 0,
	}, true
}

func readUsageColdCache(cachePath string, coldInfo os.FileInfo) (*usageColdState, bool) {
	if cachePath == "" || coldInfo == nil {
		return nil, false
	}
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		return nil, false
	}
	return decodeUsageColdCache(raw, coldInfo.Size(), coldInfo.ModTime().UnixNano())
}

func writeUsageColdCacheBestEffort(coldPath string, coldInfo os.FileInfo, buckets map[string]*UsageBucket) {
	if coldPath == "" || coldInfo == nil {
		return
	}
	cachePath := usageColdCachePathForCold(coldPath)
	if cachePath == "" || cachePath == coldPath {
		return
	}
	if encoded, err := encodeUsageColdCache(buckets, coldInfo.Size(), coldInfo.ModTime().UnixNano()); err == nil {
		_ = writeUsageStateAtomic(cachePath, encoded)
	}
}

// readUsageColdJSONOnly reads authoritative usage-cold.json.zst directly
// without consulting any optional binary cache.
func readUsageColdJSONOnly(coldPath string) (*usageColdState, os.FileInfo, error) {
	if coldPath == "" {
		return nil, nil, nil
	}
	info, err := os.Stat(coldPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	raw, err := os.ReadFile(coldPath)
	if err != nil {
		return nil, info, err
	}
	dec, err := getUsageColdZstdDecoder()
	if err != nil {
		return nil, info, err
	}
	defer putUsageColdZstdDecoder(dec)
	data, err := dec.DecodeAll(raw, nil)
	if err != nil {
		return nil, info, err
	}
	if err := checkUsageJSONVersion(data); err != nil {
		return nil, info, err
	}
	var cold usageColdState
	if err := json.Unmarshal(data, &cold); err != nil {
		return nil, info, err
	}
	if cold.Buckets == nil {
		cold.Buckets = map[string]*UsageBucket{}
	}
	for _, b := range cold.Buckets {
		if b != nil && b.TS > 0 {
			if cold.MinTS == 0 || b.TS < cold.MinTS {
				cold.MinTS = b.TS
			}
			if b.TS > cold.MaxTS {
				cold.MaxTS = b.TS
			}
		}
	}
	return &cold, info, nil
}

// readUsageColdState loads the authoritative cold archive usage-cold.json.zst,
// using the optional rebuildable binary cache (usage-cold.bin.zst) whenever its
// header strictly matches usage-cold.json.zst's (size, mtimeNS), and falling
// back silently to usage-cold.json.zst (rebuilding the cache atomically) on any
// mismatch, missing file, or corruption.
func readUsageColdState(coldPath string) (*usageColdState, os.FileInfo, error) {
	if coldPath == "" {
		return nil, nil, nil
	}
	info, err := os.Stat(coldPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if cached, ok := readUsageColdCache(usageColdCachePathForCold(coldPath), info); ok {
		return cached, info, nil
	}
	cold, info, err := readUsageColdJSONOnly(coldPath)
	if err != nil || cold == nil {
		return cold, info, err
	}
	writeUsageColdCacheBestEffort(coldPath, info, cold.Buckets)
	return cold, info, nil
}

// readUsageState reads path (merging cold compressed buckets if present). A
// missing file gives an empty state and nil info.
func readUsageState(path string) (*UsageState, os.FileInfo, error) {
	st, info, _, err := readUsageStateNormalized(path)
	return st, info, err
}

func readUsageHotState(path string) (*UsageState, os.FileInfo, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return emptyUsageState(), nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	// Single-pass version check: another version's fields may not decode at all.
	if err := checkUsageJSONVersion(data); err != nil {
		return nil, info, err
	}
	st := emptyUsageState()
	if err := json.Unmarshal(data, st); err != nil {
		return nil, info, err
	}
	empty := emptyUsageState()
	if st.Files == nil {
		st.Files = empty.Files
	}
	if st.Seen.Keys == nil {
		st.Seen = empty.Seen
	}
	if st.OpenCode == nil {
		st.OpenCode = empty.OpenCode
	}
	if st.Buckets == nil {
		st.Buckets = empty.Buckets
	}
	if st.Limits == nil {
		st.Limits = empty.Limits
	}
	return st, info, nil
}

func mergeColdBuckets(st *UsageState, cold *usageColdState) (minTS, maxTS int64, added int) {
	if st == nil || cold == nil || len(cold.Buckets) == 0 {
		return 0, 0, 0
	}
	for k, b := range cold.Buckets {
		if b == nil {
			continue
		}
		if b.TS > 0 {
			if minTS == 0 || b.TS < minTS {
				minTS = b.TS
			}
			if b.TS > maxTS {
				maxTS = b.TS
			}
		}
		// Hot usage.json wins on exact key collision if a crash happened between writes.
		if st.Buckets[k] == nil {
			st.Buckets[k] = b
			added++
		}
	}
	return minTS, maxTS, added
}

func readUsageStateNormalized(path string) (*UsageState, os.FileInfo, bool, error) {
	st, info, err := readUsageHotState(path)
	if err != nil {
		return nil, info, false, err
	}
	cold, _, coldErr := readUsageColdState(usageColdPathForState(path))
	if coldErr != nil {
		return nil, info, false, coldErr
	}
	var normalized bool
	if cold != nil && cold.Normalized {
		// Only normalize the hot buckets before merging already-normalized cold buckets.
		st.Buckets, normalized = normalizeUsageBuckets(st.Buckets)
		mergeColdBuckets(st, cold)
		return st, info, normalized, nil
	}
	mergeColdBuckets(st, cold)
	st.Buckets, normalized = normalizeUsageBuckets(st.Buckets)
	return st, info, normalized, nil
}

func moveAsideUsageFile(path string, err error) (aside string, keepReadOnly bool) {
	if errors.Is(err, errUsageNewer) {
		return "", true
	}
	aside = fmt.Sprintf("%s.bad-%d", path, time.Now().Unix())
	var old usageVersionError
	if errors.As(err, &old) {
		aside = fmt.Sprintf("%s.v%d", path, int(old))
	}
	if _, serr := os.Lstat(aside); serr == nil {
		aside = fmt.Sprintf("%s-%d", aside, time.Now().UnixNano())
	}
	if rerr := os.Rename(path, aside); rerr != nil {
		return "", false
	}
	return aside, false
}

// peekUsageColdJSONVersion reads only the leading bytes of coldPath's zstd
// stream to detect a newer schema version without decompressing the archive.
func peekUsageColdJSONVersion(coldPath string) error {
	f, err := os.Open(coldPath)
	if err != nil {
		return err
	}
	defer f.Close()
	dec, err := getUsageColdZstdDecoder()
	if err != nil {
		return err
	}
	defer putUsageColdZstdDecoder(dec)
	if err := dec.Reset(f); err != nil {
		return err
	}
	var buf [4096]byte
	n := 0
	for n < len(buf) {
		rn, rerr := dec.Read(buf[n:])
		n += rn
		if rerr != nil {
			break
		}
	}
	_ = dec.Reset(nil)
	if n == 0 {
		return nil
	}
	if ver, ok := extractUsageJSONVersion(buf[:n]); ok {
		if ver > usageStateVersion {
			return errUsageNewer
		}
	}
	return nil
}

// loadUsageHotFileForTracker reads usage.json and probes authoritative
// usage-cold.json.zst metadata (plus optional binary cache header if valid)
// without decompressing cold buckets, enabling lazy cold loading.
func loadUsageHotFileForTracker(path string) (
	st *UsageState,
	info os.FileInfo,
	coldPath string,
	coldInfo os.FileInfo,
	coldCutoff int64,
	coldMinTS int64,
	writable bool,
	normalized bool,
) {
	st, info, err := readUsageHotState(path)
	coldPath = usageColdPathForState(path)
	if coldPath != "" {
		if ci, cerr := os.Stat(coldPath); cerr == nil {
			coldInfo = ci
		} else if !errors.Is(cerr, fs.ErrNotExist) {
			coldInfo = nil
		}
	}
	if err != nil {
		if info == nil || errors.Is(err, errUsageNewer) {
			warnf("usage totals in %s are not being saved: %v", path, err)
			return nil, nil, "", nil, 0, 0, false, false
		}
		aside, _ := moveAsideUsageFile(path, err)
		if aside == "" {
			warnf("usage totals in %s can't be read (%v) or moved aside; not saving", path, err)
			return nil, nil, "", nil, 0, 0, false, false
		}
		if coldPath != "" {
			if _, serr := os.Stat(coldPath); serr == nil {
				_, _ = moveAsideUsageFile(coldPath, err)
			}
			_ = os.Remove(usageColdCachePathForState(path))
			_ = os.Remove(usageColdRollupPathForState(path))
		}
		warnf("usage totals in %s can't be read (%v); kept as %s and counted again from the agents' logs", path, err, aside)
		return nil, nil, "", nil, 0, 0, true, false
	}

	if coldInfo != nil {
		coldCutoff = st.ColdCutoff
		coldMinTS = st.ColdMinTS
		hdr, cacheOK := peekUsageColdCacheHeader(usageColdCachePathForState(path), coldInfo)
		if !cacheOK {
			if cerr := peekUsageColdJSONVersion(coldPath); errors.Is(cerr, errUsageNewer) {
				warnf("usage totals in %s are not being saved: %v", coldPath, cerr)
				return nil, nil, "", nil, 0, 0, false, false
			}
		} else if coldCutoff == 0 {
			if hdr.MaxTS > 0 {
				coldCutoff = hdr.MaxTS + usageBucketSec
			}
			coldMinTS = hdr.MinTS
		}
	}

	st.Buckets, normalized = normalizeUsageBuckets(st.Buckets)
	return st, info, coldPath, coldInfo, coldCutoff, coldMinTS, true, normalized
}

func sameUsageFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func (u *UsageTracker) rebuildHotBucketIndexLocked() {
	if u.coldCutoff <= 0 {
		u.hotBuckets = nil
		u.coldBucketCount = 0
		return
	}
	hot := make(map[string]*UsageBucket, min(len(u.state.Buckets), 1024))
	coldCount := 0
	for k, b := range u.state.Buckets {
		if b == nil {
			continue
		}
		if b.TS < u.coldCutoff {
			coldCount++
		} else {
			hot[k] = b
		}
	}
	u.hotBuckets = hot
	u.coldBucketCount = coldCount
}

func (u *UsageTracker) hotBucketsValidLocked() bool {
	if u.coldCutoff <= 0 {
		return false
	}
	if !u.coldLoaded {
		// When cold is not loaded, u.state.Buckets holds only hot buckets unless
		// a caller inserted a cold bucket (which sets coldDirty).
		return !u.coldDirty
	}
	return u.hotBuckets != nil && len(u.state.Buckets) == u.coldBucketCount+len(u.hotBuckets)
}

func (u *UsageTracker) activeHotBucketsLocked() map[string]*UsageBucket {
	if !u.coldLoaded {
		return u.state.Buckets
	}
	return u.hotBuckets
}

// ensureHotLoaded loads usage.json and authoritative usage-cold.json.zst stat
// metadata without decompressing cold buckets, so hot-only commands
// (--since 24h, --live, sessions, limits) skip cold history completely.
func (u *UsageTracker) ensureHotLoaded() {
	if u.loaded {
		return
	}
	u.loaded = true
	st, info, coldPath, coldInfo, coldCutoff, coldMinTS, writable, normalized := loadUsageHotFileForTracker(u.opts.StatePath)
	if st == nil {
		st = emptyUsageState()
	}
	u.state = st
	u.fileInfo = info
	u.coldPath = coldPath
	u.coldFileInfo = coldInfo
	u.coldCutoff = coldCutoff
	u.coldMinTS = coldMinTS
	u.coldLoaded = coldInfo == nil || !writable
	u.readOnly = !writable
	u.coldRollup.valid = false
	u.rebuildHotBucketIndexLocked()
	u.bumpStateRevLocked()
	if normalized {
		u.dirty = true
		if u.coldCutoff > 0 {
			u.coldDirty = true
		}
	}
	u.refreshPricesLocked()
}

// ensureColdLoadedLocked loads and merges the authoritative cold archive
// (via validated optional binary cache or directly from usage-cold.json.zst)
// into u.state.Buckets on demand when a query, rollup, reprice, or cold save
// needs historical buckets older than u.coldCutoff.
func (u *UsageTracker) ensureColdLoadedLocked() {
	if u.coldLoaded || u.skipColdLoad || u.readOnly {
		return
	}
	if u.coldFileInfo == nil || u.coldPath == "" {
		u.coldLoaded = true
		return
	}
	cold, coldInfo, coldErr := readUsageColdState(u.coldPath)
	if coldErr != nil {
		if coldInfo == nil || errors.Is(coldErr, errUsageNewer) {
			warnf("usage totals in %s are not being saved: %v", u.coldPath, coldErr)
			u.readOnly = true
			u.coldLoaded = true
			return
		}
		aside, _ := moveAsideUsageFile(u.coldPath, coldErr)
		if aside == "" {
			warnf("cold usage totals in %s can't be read (%v) or moved aside; not saving", u.coldPath, coldErr)
			u.readOnly = true
			u.coldLoaded = true
			return
		}
		_ = os.Remove(usageColdCachePathForCold(u.coldPath))
		_ = os.Remove(usageColdRollupPathForState(u.opts.StatePath))
		warnf("cold usage totals in %s can't be read (%v); kept as %s", u.coldPath, coldErr, aside)
		u.coldFileInfo = nil
		u.coldCutoff = 0
		u.coldMinTS = 0
		u.coldLoaded = true
		u.rebuildHotBucketIndexLocked()
		return
	}
	u.coldFileInfo = coldInfo
	minTS, maxTS, _ := mergeColdBuckets(u.state, cold)
	if minTS > 0 && (u.coldMinTS == 0 || minTS < u.coldMinTS) {
		u.coldMinTS = minTS
	}
	if maxTS > 0 && maxTS+usageBucketSec > u.coldCutoff {
		u.coldCutoff = maxTS + usageBucketSec
	}
	if cold != nil && !cold.Normalized {
		var normalized bool
		u.state.Buckets, normalized = normalizeUsageBuckets(u.state.Buckets)
		if normalized {
			u.dirty = true
			u.coldDirty = true
		}
	}
	u.coldLoaded = true
	u.rebuildHotBucketIndexLocked()
	u.bumpStateRevLocked()
}

func (u *UsageTracker) ensureLoaded() {
	u.ensureHotLoaded()
	u.ensureColdLoadedLocked()
}

// syncWithFile picks up what another process saved since this tracker last
// read or wrote the file, and tries again after a failed read. Counts not
// saved yet are dropped with their offsets, so the scan that follows reads
// them again. Caller holds scanMu and the file lock.
func (u *UsageTracker) syncWithFile() {
	u.mu.Lock()
	if !u.loaded {
		u.ensureHotLoaded()
		u.mu.Unlock()
		return
	}
	path, known, knownCold, readOnly := u.opts.StatePath, u.fileInfo, u.coldFileInfo, u.readOnly
	u.mu.Unlock()

	coldPath := usageColdPathForState(path)
	info, err := os.Stat(path)
	coldInfo, coldErr := os.Stat(coldPath)
	coldMissing := coldPath == "" || errors.Is(coldErr, fs.ErrNotExist)
	if coldErr != nil && !coldMissing {
		coldInfo = nil
	}
	if err != nil && errors.Is(err, fs.ErrNotExist) && coldMissing {
		// Never saved, or deleted under us: what is in memory is all there is.
		u.mu.Lock()
		u.fileInfo, u.coldPath, u.coldFileInfo, u.coldCutoff, u.coldMinTS, u.readOnly = nil, coldPath, nil, 0, 0, false
		u.coldLoaded = true
		u.coldRollup.valid = false
		u.dirty = u.dirty || known != nil || knownCold != nil
		u.coldDirty = u.coldDirty || knownCold != nil
		u.rebuildHotBucketIndexLocked()
		u.mu.Unlock()
		return
	}
	if err == nil && !readOnly && sameUsageFile(info, known) && (coldErr == nil || coldMissing) && sameUsageFile(coldInfo, knownCold) {
		return
	}
	st, info, coldPath, coldInfo, coldCutoff, coldMinTS, writable, normalized := loadUsageHotFileForTracker(path)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.fileInfo, u.coldPath, u.coldFileInfo, u.coldCutoff, u.coldMinTS, u.readOnly = info, coldPath, coldInfo, coldCutoff, coldMinTS, !writable
	u.coldRollup.valid = false
	if st != nil {
		u.state = st
		u.coldLoaded = coldInfo == nil || !writable
		u.dirty = normalized
		u.coldDirty = normalized && u.coldCutoff > 0
		u.rebuildHotBucketIndexLocked()
		u.bumpStateRevLocked()
	} else if writable {
		u.coldLoaded = true
		u.dirty = true // save the state in memory in place of the unreadable file
		if u.coldCutoff > 0 {
			u.coldDirty = true
		}
		u.rebuildHotBucketIndexLocked()
		u.bumpStateRevLocked()
	}
}

// lockUsageFile keeps other processes from scanning into the same usage.json.
// It returns false if another one still holds the lock after usageLockWait.
// Where files can't be locked, scans go on without.
func lockUsageFile(path string) (unlock func(), ok bool) {
	if path == "" {
		return func() {}, true
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return func() {}, true
	}
	deadline := time.Now().Add(usageLockWait)
	for {
		held, err := tryLockFile(f)
		if err == nil {
			return func() { _ = f.Close() }, true
		}
		if !held {
			_ = f.Close()
			return func() {}, true
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return func() {}, false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
