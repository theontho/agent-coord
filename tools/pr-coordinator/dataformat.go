package main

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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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
	Run  func(data string) error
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
		var f struct{ Version int }
		if err := json.Unmarshal(raw, &f); err != nil {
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
	return writeFileAtomic(filepath.Join(data, formatFile), append(raw, '\n'))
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
		if err := step.Run(data); err != nil {
			return fmt.Errorf("migrating from format %d (%s): %w", step.From, step.Desc, err)
		}
		if err := writeDataFormat(data, step.From+1); err != nil {
			return err
		}
		report(fmt.Sprintf("format %d -> %d: %s", step.From, step.From+1, step.Desc))
	}
	return nil
}

// migrateRewriteJSON re-encodes every JSON and JSON-lines file in the data
// directory (keeping key order), so all files share the Go layout.
func migrateRewriteJSON(data string) error {
	return filepath.WalkDir(data, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 || d.Name() == formatFile {
			return nil
		}
		switch {
		case strings.HasSuffix(path, ".json"):
			return rewriteJSONFile(path)
		case strings.HasSuffix(path, ".jsonl"):
			return rewriteJSONLines(path)
		}
		return nil
	})
}

func rewriteJSONFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	v, err := JSONLoads(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	out, err := marshal(v)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	var b bytes.Buffer
	if err := json.Indent(&b, out, "", " "); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return writeFileAtomic(path, b.Bytes())
}

func rewriteJSONLines(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var b strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		v, err := JSONLoads([]byte(line))
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		out, err := marshal(v)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		b.Write(out)
		b.WriteByte('\n')
	}
	return writeFileAtomic(path, []byte(b.String()))
}

// writeFileAtomic replaces path through a private temporary file.
func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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
	release := Locked("migrate.lock", false, "")
	defer release()
	err := migrateData(P.Data, func(line string) { fmt.Fprintln(app.Stdout, line) })
	if err != nil {
		fmt.Fprintf(app.Stderr, "pr-coord migrate-data: %v\n", err)
		return 1
	}
	fmt.Fprintf(app.Stdout, "%s is at data format %d\n", P.Data, dataFormatVersion)
	return 0
}
