package main

import (
	"os"
	"path/filepath"
	"testing"
)

// What "disk-pool setup" writes as root, in directories its owner controls,
// must not follow the owner's symlinks.
func TestDiskPoolSetupDoesNotFollowPlantedLinks(t *testing.T) {
	if windows {
		t.Skip("disk pools are Linux-only")
	}
	dir := t.TempDir()
	home, pool, outside := filepath.Join(dir, "home"), filepath.Join(dir, "pool"), filepath.Join(dir, "outside")
	for _, d := range []string{filepath.Join(home, ".local"), pool, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	victim := filepath.Join(outside, "victim")
	write := func(path string) {
		if err := os.WriteFile(path, []byte("safe"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, name string) {
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	write(victim)
	var chowned []string
	setConst(t, &diskPoolChown, func(f *os.File, _, _ int) error {
		chowned = append(chowned, f.Name())
		return nil
	})
	uid := os.Getuid()

	// A slot that is a link to somewhere else is refused.
	link(outside, filepath.Join(pool, "slot1"))
	if err := makeSlotDir(pool, "slot1"); err != nil {
		t.Fatal(err)
	}
	if err := giveSlot(pool, "slot1", uid, 0); err == nil || len(chowned) != 0 {
		t.Fatalf("gave away a linked slot: %v %v", err, chowned)
	}

	// A planted pool.json is replaced, not written through.
	link(victim, filepath.Join(pool, "pool.json"))
	root, err := os.OpenRoot(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := replaceInRoot(root, "pool.json", []byte("{}"), nil); err != nil {
		t.Fatal(err)
	}

	// A state directory that leads out of the home is refused.
	link(outside, filepath.Join(home, ".local", "state"))
	pointer := filepath.Join(home, ".local", "state", "agent-coord", "disk-pool.json")
	if err := writeOwned(home, pointer, []byte("{}"), uid, 0); err == nil {
		t.Fatal("wrote outside the home")
	}
	if _, err := os.Stat(filepath.Join(outside, "agent-coord")); err == nil {
		t.Fatal("made a directory outside the home")
	}
	if data, _ := os.ReadFile(victim); string(data) != "safe" {
		t.Fatalf("victim overwritten: %s", data)
	}

	// The ordinary case: directories and file are made, and given away.
	if err := os.Remove(filepath.Join(home, ".local", "state")); err != nil {
		t.Fatal(err)
	}
	if err := writeOwned(home, pointer, []byte("{}"), uid, 0); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(pointer); string(data) != "{}" || len(chowned) != 3 {
		t.Fatalf("pointer %q, chowned %v", data, chowned)
	}
}
