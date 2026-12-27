package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"
)

// What the service learns from finished runs (run times, memory and CPU
// peaks per agent and label) is a small summary of the history. It is saved
// to learned.json, next to the state, and loaded at startup, rather than
// recomputed by replaying the whole history: a replay parses every event and
// briefly needs many times the history's size in memory. The history stays
// the full record that history, report and --peaks read.
//
// The summary is rebuilt from the history (one event at a time) only when it
// is missing or unreadable; one behind the history (a crash before its last
// save) has the newer events added. Keys with no run in the LearnedForget before the newest run are dropped, so what is learned stays
// bounded however long the service runs, and outlives rotated history files.

const (
	// Version 2 keeps each memory, CPU and disk sample with its time and
	// whether it is a memory-kill bump or a capped CPU run (sizing.go).
	// Version 1 files (bare peaks and cores) are read and converted.
	learnedVersion = 2
	// LearnedSaveEvery bounds how often the ~1 MB summary is rewritten. A
	// crash before a save loses nothing: the summary is then behind the
	// history, and startup adds the newer events. Shutdown saves.
	LearnedSaveEvery = 15 * time.Minute
	LearnedForget    = 90 * 86400.0 // seconds without a run before a key is dropped
	VariantForget    = 7 * 86400.0  // the same for a label whose kind is learned too (labels.go)
)

type learnedOnDisk struct {
	Version int          `json:"version"`
	Through float64      `json:"through"` // newest history event folded in
	Keys    []learnedKey `json:"keys"`
	Kinds   bool         `json:"kinds,omitempty"` // label kinds (labels.go) are among the keys
	// Decayed CPU use per project (fairshare.go), as of UsageAt.
	Usage   map[string]float64 `json:"usage,omitempty"`
	UsageAt float64            `json:"usage_at,omitempty"`
}

type learnedKey struct {
	Agent string                  `json:"agent,omitempty"`
	Any   bool                    `json:"any,omitempty"`
	Label string                  `json:"label"`
	Repo  string                  `json:"project,omitempty"`
	Last  float64                 `json:"last"`
	Runs  []float64               `json:"runs,omitempty"`
	Peaks []int64                 `json:"peaks,omitempty"` // version 1
	Cores []float64               `json:"cores,omitempty"` // version 1
	Mem   []sizeSample            `json:"mem,omitempty"`
	CPU   []sizeSample            `json:"cpu,omitempty"`
	Disk  map[string][]sizeSample `json:"disk,omitempty"`
}

func (c *Coordinator) learnedPath() string {
	if c.learnedFile != "" {
		return c.learnedFile
	}
	return filepath.Join(filepath.Dir(c.stateFile), "learned.json")
}

func (c *Coordinator) resetLearned() {
	c.samples = map[runKey][]float64{}
	c.peakSamples = map[runKey][]sizeSample{}
	c.coresSamples = map[runKey][]sizeSample{}
	c.diskSamples = map[runKey]map[string][]sizeSample{}
	c.lastRun = map[runKey]float64{}
	c.learnedTo = 0
	c.used, c.usedAt = map[string]float64{}, 0
	c.allLabelsValid, c.allLabelsHas, c.allLabelsMedian = false, false, 0
	c.memEstCache = nil
	c.cpuEstCache = nil
	c.stateGen++
}

// loadSamples loads the learned summary once: from learned.json, else by
// replaying the history.
func (c *Coordinator) loadSamples() {
	if c.samples != nil {
		return
	}
	c.resetLearned()
	if c.memoryOnly {
		return
	}
	if c.loadLearned() {
		c.forgetLearned()
		return
	}
	c.resetLearned()
	eachHistory(0, c.historyFile, func(e map[string]any) {
		c.remember(e)
		c.learnedTo = math.Max(c.learnedTo, numOr(e, "time", 0))
	})
	c.forgetLearned()
	c.learnedDirty = true
	c.saveLearned(true)
}

// loadLearned reads learned.json and adds the history's newer events; false
// if it is missing, unreadable or of another version.
func (c *Coordinator) loadLearned() bool {
	data, err := os.ReadFile(c.learnedPath())
	if err != nil {
		return false
	}
	var disk learnedOnDisk
	if json.Unmarshal(data, &disk) != nil || (disk.Version != learnedVersion && disk.Version != 1) {
		return false
	}
	for _, k := range disk.Keys {
		key := runKey{Agent: k.Agent, Any: k.Any, Label: k.Label, Repo: k.Repo}
		c.lastRun[key] = k.Last
		if len(k.Runs) > 0 {
			c.samples[key] = k.Runs
		}
		for _, p := range k.Peaks { // version 1: undated, successful runs
			k.Mem = append(k.Mem, sizeSample{V: float64(p), T: k.Last})
		}
		for _, v := range k.Cores {
			k.CPU = append(k.CPU, sizeSample{V: v, T: k.Last})
		}
		if len(k.Mem) > 0 {
			c.peakSamples[key] = k.Mem
		}
		if len(k.CPU) > 0 {
			c.coresSamples[key] = k.CPU
		}
		if len(k.Disk) > 0 {
			c.diskSamples[key] = k.Disk
		}
	}
	if !disk.Kinds {
		c.addKinds(disk.Keys)
		c.learnedDirty = true
	}
	c.learnedTo = disk.Through
	c.learnedDirty = c.learnedDirty || disk.Version != learnedVersion // save it converted
	for project, used := range disk.Usage {
		c.used[project] = used
	}
	c.usedAt = disk.UsageAt
	if newest, ok := newestHistoryTime(c.historyFile); ok && newest > disk.Through {
		// Behind the history (a crash before its last save): add what came
		// after, keeping what was learned from history files since rotated away.
		eachHistory(disk.Through, c.historyFile, func(e map[string]any) {
			if at := numOr(e, "time", 0); at > disk.Through {
				c.remember(e)
				c.learnedTo = math.Max(c.learnedTo, at)
			}
		})
		c.learnedDirty = true
	}
	c.allLabelsValid = false
	c.memEstCache = nil
	c.cpuEstCache = nil
	c.stateGen++
	return true
}

// addKinds fills in the label kinds for a summary from before them, from
// its labels' samples, the labels run longest ago first.
func (c *Coordinator) addKinds(keys []learnedKey) {
	labels := []learnedKey{}
	for _, k := range keys {
		if k.Any && k.Repo == "" && labelKind(k.Label) != k.Label {
			labels = append(labels, k)
		}
	}
	sort.SliceStable(labels, func(i, j int) bool { return labels[i].Last < labels[j].Last })
	for _, k := range labels {
		from, to := anyKey(k.Label), anyKey(labelKind(k.Label))
		c.lastRun[to] = math.Max(c.lastRun[to], k.Last)
		c.samples[to] = lastN(append(c.samples[to], c.samples[from]...), RunsKept)
		c.peakSamples[to] = lastN(append(c.peakSamples[to], c.peakSamples[from]...), MemHistoryKeep)
		c.coresSamples[to] = lastN(append(c.coresSamples[to], c.coresSamples[from]...), CPULearnKeep)
	}
	c.allLabelsValid = false
	c.memEstCache = nil
	c.cpuEstCache = nil
	c.stateGen++
}

// forgetLearned drops keys whose newest run is LearnedForget older than the
// newest run of all: an idle host forgets nothing just because time passed.
func (c *Coordinator) forgetLearned() {
	newest := c.learnedTo
	for _, last := range c.lastRun {
		newest = math.Max(newest, last)
	}
	cutoff := newest - LearnedForget
	for key, last := range c.lastRun {
		// What one variant of a label taught is also kept under its kind.
		variant := key.Repo == "" && labelKind(key.Label) != key.Label
		if last < cutoff || (variant && last < newest-VariantForget) {
			delete(c.lastRun, key)
			delete(c.samples, key)
			delete(c.peakSamples, key)
			delete(c.coresSamples, key)
			delete(c.diskSamples, key)
			delete(c.memEstCache, key)
			delete(c.cpuEstCache, key)
			c.allLabelsValid = false
			c.learnedDirty = true
			c.stateGen++
		}
	}
}

// snapshotLearned builds a learnedOnDisk snapshot under c.mu.Lock(). When
// clone is true, slices and maps are copied so encoding can run off-lock.
func (c *Coordinator) snapshotLearned(clone bool) (learnedOnDisk, string) {
	c.forgetLearned()
	disk := learnedOnDisk{
		Version: learnedVersion,
		Kinds:   true,
		Through: c.learnedTo,
		Keys:    make([]learnedKey, 0, len(c.lastRun)),
		Usage:   c.usageSaved(),
		UsageAt: c.usedAt,
	}
	keys := make([]runKey, 0, len(c.lastRun))
	for key := range c.lastRun {
		keys = append(keys, key)
	}
	sortRunKeys(keys)
	for _, key := range keys {
		runs := c.samples[key]
		mem := c.peakSamples[key]
		cpu := c.coresSamples[key]
		dsk := c.diskSamples[key]
		if clone {
			runs = slices.Clone(runs)
			mem = slices.Clone(mem)
			cpu = slices.Clone(cpu)
			if len(dsk) > 0 {
				cp := make(map[string][]sizeSample, len(dsk))
				for mount, list := range dsk {
					cp[mount] = slices.Clone(list)
				}
				dsk = cp
			}
		}
		disk.Keys = append(disk.Keys, learnedKey{
			Agent: key.Agent, Any: key.Any, Label: key.Label, Repo: key.Repo,
			Last: c.lastRun[key], Runs: runs, Mem: mem, CPU: cpu, Disk: dsk,
		})
	}
	return disk, c.learnedPath()
}

// writeLearnedDisk encodes and atomically writes learned.json. Safe to call
// outside c.mu; serialized by c.learnedWriteMu.
func (c *Coordinator) writeLearnedDisk(disk learnedOnDisk, path string) bool {
	c.learnedWriteMu.Lock()
	defer c.learnedWriteMu.Unlock()
	data, err := json.Marshal(disk)
	if err != nil {
		return false
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		c.stderr("agent-coord: learned: %v", err)
		return false
	}
	if err := os.Rename(tmp, path); err != nil {
		c.stderr("agent-coord: learned: %v", err)
		return false
	}
	return true
}

// saveLearned writes learned.json if it changed, at most every
// LearnedSaveEvery unless now is set. Periodic saves (!now) snapshot under
// c.mu and encode/write off-lock so the coordinator lock never stalls on JSON
// encoding or disk I/O.
func (c *Coordinator) saveLearned(now bool) {
	if c.memoryOnly || c.samples == nil || !c.learnedDirty || (!now && time.Since(c.learnedAt) < LearnedSaveEvery) {
		return
	}
	if !now {
		if c.learnedSaving {
			return
		}
		disk, path := c.snapshotLearned(true)
		c.learnedDirty = false
		c.learnedAt = time.Now()
		c.learnedSaving = true
		c.learnedWG.Add(1)
		go func() {
			defer c.learnedWG.Done()
			ok := c.writeLearnedDisk(disk, path)
			c.mu.Lock()
			c.learnedSaving = false
			if !ok {
				c.learnedDirty = true
			}
			c.mu.Unlock()
		}()
		return
	}
	disk, path := c.snapshotLearned(false)
	if c.writeLearnedDisk(disk, path) {
		c.learnedDirty = false
		c.learnedAt = time.Now()
	}
}

// flushLearned waits for any in-flight async learned save to finish, then
// writes any remaining dirty learned summary outside c.mu.
func (c *Coordinator) flushLearned() {
	if c.memoryOnly {
		return
	}
	c.learnedWG.Wait()
	c.mu.Lock()
	if c.samples == nil || !c.learnedDirty {
		c.mu.Unlock()
		return
	}
	disk, path := c.snapshotLearned(true)
	c.learnedDirty = false
	c.learnedAt = time.Now()
	c.mu.Unlock()
	if !c.writeLearnedDisk(disk, path) {
		c.mu.Lock()
		c.learnedDirty = true
		c.mu.Unlock()
	}
}

func sortRunKeys(keys []runKey) {
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		if a.Label != b.Label {
			return a.Label < b.Label
		}
		if a.Any != b.Any {
			return a.Any
		}
		return a.Agent < b.Agent
	})
}

// newestHistoryTime is the time of the last event in the current history
// file, reading only its tail.
func newestHistoryTime(path string) (float64, bool) {
	if path == "" {
		path = HistoryFile
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return 0, false
	}
	const tail = 64 * 1024
	start := max(0, st.Size()-tail)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return 0, false
	}
	data, err := io.ReadAll(bufio.NewReader(f))
	if err != nil {
		return 0, false
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		var e map[string]any
		if json.Unmarshal(lines[i], &e) == nil && e != nil {
			return numOr(e, "time", 0), true
		}
	}
	return 0, false
}
