package main

// Enforced per-job disk leases from a pre-provisioned pool of quota'd
// directories (Linux; #12).
//
// Because no common Linux filesystem lets an unprivileged process create a
// directory quota at job time, a one-time root command (through sudo-session)
// provisions a fixed pool of slots on XFS (project quotas), btrfs (subvolumes
// with qgroup limits) or ZFS (datasets with refquota), chowned to the user:
//
//	sudo-session run -- agent-coord disk-pool setup \
//	    --fs btrfs --path /srv/agent-disk --slots "4x50G,4x200G"
//
// ext4 project quotas are explicitly refused because file owners can change
// project IDs with chattr -p to bypass the cap.
//
// Once provisioned, "agent-coord run --disk-slot SIZE" waits for a free slot
// >= SIZE (smallest fit), empties its contents, exports AGENT_COORD_DISK
// (and AGENT_COORD_DISK_SLOT), and empties it again at lease end (or keeps it
// for a follow-up job when --keep is set). Slot definitions and live held/kept
// state persist in state.json across service restarts.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultXFSBaseProjID is the starting XFS project ID assigned to slot1.
	DefaultXFSBaseProjID = 10000

	ext4RefusalMsg = "ext4 project quotas are refused: file owners can change project IDs (chattr -p) to bypass the cap; use xfs, btrfs, or zfs instead"
)

var (
	diskSlotNamePattern = regexp.MustCompile(`^slot([1-9][0-9]*)$`)
	diskSlotSpecItem    = regexp.MustCompile(`^([1-9][0-9]*)[xX](.+)$`)

	// Hooks replaceable in tests.
	diskPoolRun = func(name string, args ...string) (string, error) {
		return runOutput(30*time.Second, "", name, args...)
	}
	diskPoolEuid         = os.Geteuid
	diskPoolEtcProjects  = "/etc/projects"
	diskPoolEtcProjID    = "/etc/projid"
	diskPoolChown        = func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) }
	diskPoolLookupUser   = user.Lookup
	diskPoolStatePointer = func() string { return filepath.Join(filepath.Dir(StateFile), "disk-pool.json") }
	diskSlotQuotaHitFn   = diskSlotQuotaHit
	diskSlotFSStatFn     = diskSlotFSStat

	diskQuotaProbeBuf [4096]byte
	errQuotaReached   = errors.New("disk slot quota reached")

	diskPoolNegTTL     = 1 * time.Second
	diskPoolCacheMu    sync.Mutex
	diskPoolPtrCache   = map[string]diskPoolPtrCacheEntry{}
	diskPoolManifestSz = map[string]diskPoolManifestSizeEntry{}
)

type diskPoolPtrCacheEntry struct {
	exists       bool
	mtime        time.Time
	size         int64
	manifestPath string
	checkedAt    time.Time
}

type diskPoolManifestSizeEntry struct {
	mtime time.Time
	size  int64
}

func invalidateDiskPoolCache(ptrPath string) {
	diskPoolCacheMu.Lock()
	if ptrPath == "" {
		clear(diskPoolPtrCache)
		clear(diskPoolManifestSz)
	} else {
		if entry, ok := diskPoolPtrCache[ptrPath]; ok && entry.manifestPath != "" {
			delete(diskPoolManifestSz, entry.manifestPath)
		}
		delete(diskPoolPtrCache, ptrPath)
	}
	diskPoolCacheMu.Unlock()
}

// DiskSlot is one quota'd directory in the pre-provisioned pool.
type DiskSlot struct {
	Name    string  `json:"name"`
	Path    string  `json:"path"`
	Size    int64   `json:"size"`
	ProjID  int     `json:"projid,omitempty"`  // XFS project ID
	Dataset string  `json:"dataset,omitempty"` // ZFS dataset name
	State   string  `json:"state"`             // "free", "held", "kept", or "cleaning" (being emptied)
	Lease   string  `json:"lease,omitempty"`   // holding lease ID when State == "held"
	Agent   string  `json:"agent,omitempty"`   // holding or keeping agent
	Since   float64 `json:"since,omitempty"`   // when granted
	KeptAt  float64 `json:"kept_at,omitempty"` // when kept (--keep)
}

// DiskPoolState is the pool definition and live slot states persisted in
// state.json (and mirrored as the definition in <path>/pool.json).
type DiskPoolState struct {
	FS      string      `json:"fs"`
	Path    string      `json:"path"`
	Mount   string      `json:"mount,omitempty"`
	Dataset string      `json:"dataset,omitempty"`
	Owner   string      `json:"owner,omitempty"`
	Slots   []*DiskSlot `json:"slots"`
}

// diskPoolPointer is written to <stateDir>/disk-pool.json so the service finds
// the pool manifest automatically after setup.
type diskPoolPointer struct {
	Path string `json:"path"`
}

// parseDiskSlotSpec parses "4x50G,4x200G" into an expanded list of slot sizes.
func parseDiskSlotSpec(spec string) ([]int64, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, errors.New("empty --slots specification (e.g. \"4x50G,4x200G\")")
	}
	var sizes []int64
	for _, raw := range strings.Split(spec, ",") {
		part := strings.TrimSpace(raw)
		if part == "" {
			continue
		}
		m := diskSlotSpecItem.FindStringSubmatch(part)
		if m == nil {
			return nil, fmt.Errorf("invalid slot item %q (want COUNTxSIZE, e.g. 4x50G)", part)
		}
		count, err := strconv.Atoi(m[1])
		if err != nil || count <= 0 || count > 256 {
			return nil, fmt.Errorf("invalid slot count in %q (must be 1..256)", part)
		}
		sz, err := parseSize(m[2])
		if err != nil || sz <= 0 {
			return nil, fmt.Errorf("invalid slot size in %q: %v", part, err)
		}
		for i := 0; i < count; i++ {
			sizes = append(sizes, sz)
		}
	}
	if len(sizes) == 0 {
		return nil, errors.New("no slots specified")
	}
	if len(sizes) > 256 {
		return nil, fmt.Errorf("too many slots (%d; max 256)", len(sizes))
	}
	return sizes, nil
}

// detectFSAt detects the mount point, filesystem type, mount source, and super
// options for path from mountInfoPath (/proc/self/mountinfo).
func detectFSAt(path string) (mount, fsType, source, superOpts string, ok bool) {
	mount, fsType, source, superOpts, _, ok = detectFSInfoAt(path)
	return mount, fsType, source, superOpts, ok
}

func detectFSInfoAt(path string) (mount, fsType, source, superOpts, mountRoot string, ok bool) {
	data, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return "", "", "", "", "", false
	}
	abs := resolvePath(expandUser(path))
	// Walk up to nearest existing parent if path doesn't exist yet.
	cur := abs
	for {
		if _, err := os.Stat(cur); err == nil || filepath.Dir(cur) == cur {
			break
		}
		cur = filepath.Dir(cur)
	}
	var bestMount, bestFS, bestSrc, bestOpts, bestRoot string
	bestLen := -1
	for _, line := range strings.Split(string(data), "\n") {
		left, right, found := strings.Cut(line, " - ")
		if !found {
			continue
		}
		lf := strings.Fields(left)
		rf := strings.Fields(right)
		if len(lf) < 5 || len(rf) < 2 {
			continue
		}
		point := filepath.Clean(strings.ReplaceAll(lf[4], `\040`, " "))
		prefix := point
		sep := string(filepath.Separator)
		if !strings.HasSuffix(prefix, sep) {
			prefix += sep
		}
		if cur == point || strings.HasPrefix(cur, prefix) {
			if len(point) > bestLen {
				bestLen = len(point)
				bestMount, bestFS, bestSrc, bestRoot = point, rf[0], rf[1], lf[3]
				if len(rf) >= 3 {
					bestOpts = rf[2]
				} else {
					bestOpts = ""
				}
			}
		}
	}
	return bestMount, bestFS, bestSrc, bestOpts, bestRoot, bestLen >= 0
}

// safePoolRoot rejects dangerous pool root paths so emptying a slot can never
// touch a system or home root.
func safePoolRoot(path string) error {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("disk-pool path must be absolute: %s", path)
	}
	for _, bad := range []string{"/", "/etc", "/usr", "/var", "/bin", "/sbin", "/lib", "/dev", "/proc", "/sys", "/tmp", homeDir()} {
		if clean == filepath.Clean(bad) {
			return fmt.Errorf("refusing %s as a disk-pool root; use a dedicated directory (e.g. /srv/agent-disk)", clean)
		}
	}
	return nil
}

// safeSlotPath verifies slotPath is a direct child of poolRoot named slotN and
// is a real directory (not a symlink).
func safeSlotPath(poolRoot, slotName, slotPath string) bool {
	if poolRoot == "" || !diskSlotNamePattern.MatchString(slotName) {
		return false
	}
	if err := safePoolRoot(poolRoot); err != nil {
		return false
	}
	want := filepath.Join(filepath.Clean(poolRoot), slotName)
	if filepath.Clean(slotPath) != want {
		return false
	}
	info, err := os.Lstat(want)
	return err == nil && info.IsDir()
}

// emptyDirContents removes every child inside dir while leaving dir itself
// intact (preserving XFS project quota root, btrfs subvolume, or ZFS dataset).
func emptyDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var firstErr error
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		removeTree(p)
		if _, err := os.Lstat(p); err == nil && firstErr == nil {
			firstErr = fmt.Errorf("could not remove %s", p)
		}
	}
	return firstErr
}

// diskSlotQuotaHit checks whether a failed job hit its disk slot's quota by
// testing a tiny 4 KiB probe write (immediately removed) for EDQUOT/ENOSPC, or
// checking whether slot usage reached >= 95% of slotSize.
func diskSlotQuotaHit(slotPath string, slotSize int64) bool {
	if slotPath == "" {
		return false
	}
	probe := filepath.Join(slotPath, fmt.Sprintf(".agent-coord-quota-probe-%d", os.Getpid()))
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if isQuotaErr(err) {
			return true
		}
	} else {
		_, werr := f.Write(diskQuotaProbeBuf[:])
		serr := f.Sync()
		_ = f.Close()
		_ = os.Remove(probe)
		if isQuotaErr(werr) || isQuotaErr(serr) {
			return true
		}
	}
	if slotSize > 0 {
		quota := slotSize * 95 / 100
		if total, avail, ok := diskSlotFSStatFn(slotPath); ok && total > 0 && avail >= 0 && avail <= total {
			diff := total - slotSize
			if diff < 0 {
				diff = -diff
			}
			// O(1) statfs fast path when the slot sits on a dedicated mount/quota
			// whose reported capacity matches slotSize within ±5%.
			if diff <= slotSize/20 {
				used := total - avail
				if used >= quota || avail <= slotSize*2/100 {
					return true
				}
				if used < slotSize*90/100 && avail > slotSize*10/100 {
					return false
				}
				// Near the 90–95% boundary: conservatively fall back to walking.
			}
		}
		if treeBytesAtLeast(slotPath, quota) {
			return true
		}
	}
	return false
}

// treeBytesAtLeast reports whether allocated bytes under path reach at least
// limit, stopping immediately once limit is reached.
func treeBytesAtLeast(path string, limit int64) bool {
	if limit <= 0 {
		return true
	}
	var total int64
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == path {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		total += allocated(info)
		if total >= limit {
			return errQuotaReached
		}
		return nil
	})
	return errors.Is(err, errQuotaReached) || total >= limit
}

// ---------------------------------------------------------------- setup (one-time root via sudo-session)

type setupStep struct {
	desc string
	run  func() error
}

// upsertColonLine ensures path contains a line "key:value" (replacing any
// existing line with the same key), idempotently.
func upsertColonLine(path, key, value string) error {
	want := key + ":" + value
	var lines []string
	if data, err := os.ReadFile(path); err == nil {
		lines = strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	found := false
	changed := false
	out := make([]string, 0, len(lines)+1)
	for _, line := range lines {
		if line == "" && len(lines) == 1 {
			continue
		}
		if k, _, ok := strings.Cut(line, ":"); ok && k == key {
			if line != want {
				changed = true
			}
			out = append(out, want)
			found = true
		} else {
			out = append(out, line)
		}
	}
	if !found {
		out = append(out, want)
		changed = true
	}
	if !changed {
		return nil
	}
	return os.WriteFile(path, []byte(strings.Join(out, "\n")+"\n"), 0o644)
}

func resolveOwner(ownerName string) (name string, uid, gid int, ownerHome string, err error) {
	if ownerName == "" {
		ownerName = strings.TrimSpace(os.Getenv("SUDO_USER"))
	}
	if ownerName == "" {
		u, uerr := user.Current()
		if uerr != nil {
			return "", os.Getuid(), os.Getgid(), homeDir(), nil
		}
		ownerName = u.Username
	}
	u, err := diskPoolLookupUser(ownerName)
	if err != nil {
		return "", 0, 0, "", fmt.Errorf("unknown --owner user %q: %w", ownerName, err)
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil {
		return "", 0, 0, "", fmt.Errorf("invalid uid/gid for %q", ownerName)
	}
	return u.Username, uid, gid, u.HomeDir, nil
}

func cmdDiskPool(a *Args) (int, error) {
	switch a.DiskPoolAction {
	case "setup":
		return diskPoolSetup(a)
	case "status":
		return diskPoolStatusCLI(a.JSON)
	case "release":
		return diskPoolReleaseCLI(a)
	default:
		return 0, &usageError{"agent-coord disk-pool", "expected setup, status or release"}
	}
}

func diskPoolSetup(a *Args) (int, error) {
	fsChoice := strings.ToLower(strings.TrimSpace(a.DiskPoolFS))
	if fsChoice == "ext4" {
		return 0, fail("agent-coord disk-pool setup: %s", ext4RefusalMsg)
	}
	if fsChoice != "xfs" && fsChoice != "btrfs" && fsChoice != "zfs" {
		return 0, &usageError{"agent-coord disk-pool setup", "argument --fs: choose from 'xfs', 'btrfs', 'zfs' (ext4 is refused)"}
	}
	if a.DiskPoolPath == "" {
		return 0, &usageError{"agent-coord disk-pool setup", "argument --path is required"}
	}
	poolPath := filepath.Clean(expandUser(a.DiskPoolPath))
	if err := safePoolRoot(poolPath); err != nil {
		return 0, fail("agent-coord disk-pool setup: %v", err)
	}
	sizes, err := parseDiskSlotSpec(a.DiskPoolSlots)
	if err != nil {
		return 0, &usageError{"agent-coord disk-pool setup", "argument --slots: " + err.Error()}
	}
	baseProjID := a.BaseProjID
	if baseProjID == 0 {
		baseProjID = DefaultXFSBaseProjID
	}
	if baseProjID < 1 {
		return 0, &usageError{"agent-coord disk-pool setup", "argument --base-projid must be positive"}
	}

	// Detect filesystem at poolPath and refuse ext4 (or mismatch).
	mount, detectedFS, source, superOpts, detected := detectFSAt(poolPath)
	if detected {
		if detectedFS == "ext4" {
			return 0, fail("agent-coord disk-pool setup: %s sits on ext4 (%s): %s", poolPath, mount, ext4RefusalMsg)
		}
		if detectedFS != fsChoice {
			return 0, fail("agent-coord disk-pool setup: %s is on %s (%s), not %s", poolPath, detectedFS, mount, fsChoice)
		}
		if fsChoice == "xfs" && superOpts != "" &&
			!strings.Contains(superOpts, "pquota") && !strings.Contains(superOpts, "prjquota") && !strings.Contains(superOpts, "pqnoenforce") {
			errln("agent-coord: warning: XFS mount %s does not show pquota/prjquota in mount options (%s); remount with -o prjquota if xfs_quota fails", mount, superOpts)
		}
	} else {
		mount = poolPath
	}

	dataset := strings.TrimSpace(a.DiskPoolDataset)
	if fsChoice == "zfs" && dataset == "" {
		if detected && source != "" && !strings.HasPrefix(source, "/") {
			dataset = source
		} else {
			return 0, fail("agent-coord disk-pool setup: ZFS requires --dataset POOL/DATASET (could not detect dataset from mountinfo)")
		}
	}

	ownerName, uid, gid, ownerHome, err := resolveOwner(a.DiskPoolOwner)
	if err != nil {
		return 0, fail("agent-coord disk-pool setup: %v", err)
	}

	// Build slot manifest and exact step plan.
	pool := &DiskPoolState{
		FS:      fsChoice,
		Path:    poolPath,
		Mount:   mount,
		Dataset: dataset,
		Owner:   ownerName,
		Slots:   make([]*DiskSlot, 0, len(sizes)),
	}
	var steps []setupStep
	steps = append(steps, setupStep{
		// The pool directory stays root's: only the slots are the owner's.
		desc: fmt.Sprintf("mkdir -p -m 0755 %s", poolPath),
		run:  func() error { return os.MkdirAll(poolPath, 0o755) },
	})

	if fsChoice == "btrfs" {
		steps = append(steps, setupStep{
			desc: fmt.Sprintf("btrfs quota enable %s (idempotent if already enabled)", mount),
			run: func() error {
				// Prefer simple quotas (Linux 6.7+) when supported; fall back to standard qgroups.
				if _, err := diskPoolRun("btrfs", "quota", "enable", "--simple", mount); err == nil {
					return nil
				}
				outStr, err := diskPoolRun("btrfs", "quota", "enable", mount)
				if err != nil && !strings.Contains(strings.ToLower(outStr+err.Error()), "already") {
					// Re-check if qgroups already work before failing.
					if _, chk := diskPoolRun("btrfs", "qgroup", "show", mount); chk != nil {
						return fmt.Errorf("btrfs quota enable %s: %w", mount, err)
					}
				}
				return nil
			},
		})
	}

	for i, sz := range sizes {
		n := i + 1
		name := fmt.Sprintf("slot%d", n)
		slotPath := filepath.Join(poolPath, name)
		slot := &DiskSlot{Name: name, Path: slotPath, Size: sz, State: "free"}

		switch fsChoice {
		case "xfs":
			projID := baseProjID + i
			projName := "agent-coord-" + name
			slot.ProjID = projID
			steps = append(steps,
				setupStep{
					desc: fmt.Sprintf("mkdir -p %s", slotPath),
					run:  func() error { return makeSlotDir(poolPath, name) },
				},
				setupStep{
					desc: fmt.Sprintf("ensure %s has %d:%s and %s has %s:%d",
						diskPoolEtcProjects, projID, slotPath, diskPoolEtcProjID, projName, projID),
					run: func() error {
						if err := upsertColonLine(diskPoolEtcProjects, strconv.Itoa(projID), slotPath); err != nil {
							return err
						}
						return upsertColonLine(diskPoolEtcProjID, projName, strconv.Itoa(projID))
					},
				},
				setupStep{
					desc: fmt.Sprintf("xfs_quota -x -c 'project -s %s' %s", projName, mount),
					run: func() error {
						_, err := diskPoolRun("xfs_quota", "-x", "-c", "project -s "+projName, mount)
						return err
					},
				},
				setupStep{
					desc: fmt.Sprintf("xfs_quota -x -c 'limit -p bhard=%d %s' %s", sz, projName, mount),
					run: func() error {
						_, err := diskPoolRun("xfs_quota", "-x", "-c", fmt.Sprintf("limit -p bhard=%d %s", sz, projName), mount)
						return err
					},
				},
			)
		case "btrfs":
			steps = append(steps,
				setupStep{
					desc: fmt.Sprintf("btrfs subvolume create %s (if absent)", slotPath),
					run: func() error {
						if info, err := os.Lstat(slotPath); err == nil && info.IsDir() {
							return nil
						}
						_, err := diskPoolRun("btrfs", "subvolume", "create", slotPath)
						return err
					},
				},
				setupStep{
					desc: fmt.Sprintf("btrfs qgroup limit %d %s", sz, slotPath),
					run: func() error {
						_, err := diskPoolRun("btrfs", "qgroup", "limit", strconv.FormatInt(sz, 10), slotPath)
						return err
					},
				},
			)
		case "zfs":
			ds := dataset + "/" + name
			slot.Dataset = ds
			steps = append(steps,
				setupStep{
					desc: fmt.Sprintf("zfs create -o mountpoint=%s %s (if absent)", slotPath, ds),
					run: func() error {
						if _, err := diskPoolRun("zfs", "list", "-H", "-o", "name", ds); err == nil {
							return nil
						}
						_, err := diskPoolRun("zfs", "create", "-o", "mountpoint="+slotPath, ds)
						return err
					},
				},
				setupStep{
					desc: fmt.Sprintf("zfs set refquota=%d %s", sz, ds),
					run: func() error {
						_, err := diskPoolRun("zfs", "set", fmt.Sprintf("refquota=%d", sz), ds)
						return err
					},
				},
			)
		}

		steps = append(steps, setupStep{
			desc: fmt.Sprintf("chown %s %s && chmod 0700 %s", ownerName, slotPath, slotPath),
			run:  func() error { return giveSlot(poolPath, name, uid, gid) },
		})
		pool.Slots = append(pool.Slots, slot)
	}

	manifestPath := filepath.Join(poolPath, "pool.json")
	pointerPath := diskPoolStatePointerFor(ownerHome)
	steps = append(steps, setupStep{
		desc: fmt.Sprintf("write pool manifest %s and register %s", manifestPath, pointerPath),
		run: func() error {
			data, err := json.MarshalIndent(pool, "", "  ")
			if err != nil {
				return err
			}
			data = append(data, '\n')
			root, err := os.OpenRoot(poolPath)
			if err != nil {
				return err
			}
			defer root.Close()
			if err := replaceInRoot(root, "pool.json", data, nil); err != nil {
				return err
			}
			ptrData, _ := json.MarshalIndent(diskPoolPointer{Path: poolPath}, "", "  ")
			if err := writeOwned(ownerHome, pointerPath, append(ptrData, '\n'), uid, gid); err != nil {
				return err
			}
			invalidateDiskPoolCache(pointerPath)
			return nil
		},
	})

	out("disk-pool plan (%s, %d slots at %s, owner %s):", fsChoice, len(pool.Slots), poolPath, ownerName)
	for _, s := range steps {
		out("  %s", s.desc)
	}
	if a.DryRun {
		out("")
		out("dry-run: no changes made")
		return 0, nil
	}
	if goos != "linux" {
		return 0, fail("agent-coord disk-pool setup: enforced disk-pool quotas are Linux-only")
	}
	if diskPoolEuid() != 0 {
		return 0, fail("agent-coord disk-pool setup needs root; run with:\n  sudo-session run -- agent-coord disk-pool setup --fs %s --path %s --slots %q\n(or pass --dry-run to preview)",
			fsChoice, poolPath, a.DiskPoolSlots)
	}
	for _, s := range steps {
		if err := s.run(); err != nil {
			return 0, fail("agent-coord disk-pool setup: %s: %v", s.desc, err)
		}
	}
	out("")
	out("provisioned %d slots in %s (%s); use with: agent-coord run --disk-slot SIZE ...", len(pool.Slots), poolPath, fsChoice)
	return 0, nil
}

func diskPoolStatePointerFor(ownerHome string) string {
	if os.Getenv("AGENT_COORD_STATE_DIR") != "" {
		return diskPoolStatePointer()
	}
	if ownerHome != "" && ownerHome != homeDir() {
		return filepath.Join(ownerHome, ".local", "state", "agent-coord", "disk-pool.json")
	}
	return diskPoolStatePointer()
}

func diskPoolStatusCLI(asJSON bool) (int, error) {
	r, err := request(map[string]any{"op": "disk_pool", "action": "status"})
	if err != nil {
		return 0, err
	}
	if asJSON {
		out("%s", marshalIndent(r))
		return 0, nil
	}
	pool, _ := r["disk_pool"].(map[string]any)
	if len(pool) == 0 {
		out("no disk pool configured (run: sudo-session run -- agent-coord disk-pool setup --fs xfs|btrfs|zfs --path DIR --slots \"4x50G,4x200G\")")
		return 0, nil
	}
	printDiskPool(pool, nowFn())
	return 0, nil
}

func diskPoolReleaseCLI(a *Args) (int, error) {
	req := map[string]any{
		"op":     "disk_pool",
		"action": "release",
		"agent":  a.Agent,
		"slot":   a.Name,
		"all":    a.All,
		"force":  a.Force,
	}
	r, err := request(req)
	if err != nil {
		return 0, err
	}
	released := strList(r["released"])
	if len(released) == 0 {
		out("no kept disk slots to release")
	} else {
		out("released disk slots: %s", strings.Join(released, ", "))
	}
	return 0, nil
}

func printDiskPool(pool map[string]any, now float64) {
	slots, _ := pool["slots"].([]any)
	freeCount := 0
	for _, item := range slots {
		s, _ := item.(map[string]any)
		if str(s["state"]) == "free" {
			freeCount++
		}
	}
	out("disk pool: %s (%s, %d/%d free)", str(pool["path"]), str(pool["fs"]), freeCount, len(slots))
	for _, item := range slots {
		s, _ := item.(map[string]any)
		state := str(s["state"])
		detail := ""
		switch state {
		case "held":
			detail = fmt.Sprintf(" %s (%s, %.0f min)", str(s["lease"]), str(s["agent"]), (now-fv(s["since"]))/60)
		case "kept":
			detail = fmt.Sprintf(" %s (kept %.0f min)", str(s["agent"]), (now-fv(s["kept_at"]))/60)
		}
		out("  slot   %-8s %6s  %-4s  %s%s", str(s["name"]), humanV(s["size"]), state, str(s["path"]), detail)
	}
}

// ---------------------------------------------------------------- coordinator pool management

// reloadDiskPool loads the pool manifest (from disk-pool.json next to
// stateFile, or config.DiskPool) when its file changes, merging slot
// definitions into State.DiskPool while preserving held/kept runtime state.
func (c *Coordinator) reloadDiskPool() {
	c.reloadDiskPoolMode(false)
}

// reloadDiskPoolForce bypasses the negative ENOENT TTL on disk-pool.json so
// explicit disk-slot requests and disk-pool commands discover newly created
// pools immediately while still reusing the mtime+size positive cache.
func (c *Coordinator) reloadDiskPoolForce() {
	c.reloadDiskPoolMode(true)
}

func (c *Coordinator) reloadDiskPoolMode(force bool) {
	if c.memoryOnly {
		return
	}
	manifestPath := c.diskPoolManifestPath(force)
	if manifestPath == "" {
		return
	}
	st, err := os.Stat(manifestPath)
	if err != nil {
		return
	}
	if c.diskPoolLoaded && c.State.DiskPool != nil && c.diskPoolPath == manifestPath && st.ModTime().Equal(c.diskPoolMtime) {
		diskPoolCacheMu.Lock()
		ms, ok := diskPoolManifestSz[manifestPath]
		diskPoolCacheMu.Unlock()
		if ok && ms.mtime.Equal(st.ModTime()) && ms.size == st.Size() {
			return
		}
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return
	}
	var loaded DiskPoolState
	if err := json.Unmarshal(data, &loaded); err != nil {
		c.stderr("agent-coord: disk-pool manifest %s: %v", manifestPath, err)
		return
	}
	c.diskPoolLoaded = true
	c.diskPoolPath = manifestPath
	c.diskPoolMtime = st.ModTime()
	diskPoolCacheMu.Lock()
	if len(diskPoolManifestSz) > 64 {
		clear(diskPoolManifestSz)
	}
	diskPoolManifestSz[manifestPath] = diskPoolManifestSizeEntry{mtime: st.ModTime(), size: st.Size()}
	diskPoolCacheMu.Unlock()

	prev := map[string]*DiskSlot{}
	if c.State.DiskPool != nil {
		for _, s := range c.State.DiskPool.Slots {
			prev[s.Name] = s
		}
	}
	for _, s := range loaded.Slots {
		if old, ok := prev[s.Name]; ok && old.Path == s.Path && old.State != "free" {
			s.State, s.Lease, s.Agent, s.Since, s.KeptAt = old.State, old.Lease, old.Agent, old.Since, old.KeptAt
		} else {
			s.State, s.Lease, s.Agent, s.Since, s.KeptAt = "free", "", "", 0, 0
		}
	}
	c.State.DiskPool = &loaded
	c.stateGen++
}

func (c *Coordinator) diskPoolManifestPath(force bool) string {
	if c.config != nil && c.config.DiskPool != "" {
		return filepath.Join(expandUser(c.config.DiskPool), "pool.json")
	}
	ptrPath := filepath.Join(filepath.Dir(c.stateFile), "disk-pool.json")
	now := time.Now()

	diskPoolCacheMu.Lock()
	entry, cached := diskPoolPtrCache[ptrPath]
	diskPoolCacheMu.Unlock()

	if cached && !force && !entry.exists && now.Sub(entry.checkedAt) < diskPoolNegTTL {
		return ""
	}
	st, err := os.Stat(ptrPath)
	if err != nil {
		diskPoolCacheMu.Lock()
		if len(diskPoolPtrCache) > 64 {
			clear(diskPoolPtrCache)
		}
		diskPoolPtrCache[ptrPath] = diskPoolPtrCacheEntry{exists: false, checkedAt: now}
		diskPoolCacheMu.Unlock()
		return ""
	}
	if cached && entry.exists && st.ModTime().Equal(entry.mtime) && st.Size() == entry.size {
		return entry.manifestPath
	}
	data, err := os.ReadFile(ptrPath)
	if err != nil {
		return ""
	}
	var p diskPoolPointer
	manifest := ""
	if json.Unmarshal(data, &p) == nil && p.Path != "" {
		manifest = filepath.Join(p.Path, "pool.json")
	}
	diskPoolCacheMu.Lock()
	if len(diskPoolPtrCache) > 64 {
		clear(diskPoolPtrCache)
	}
	diskPoolPtrCache[ptrPath] = diskPoolPtrCacheEntry{
		exists:       true,
		mtime:        st.ModTime(),
		size:         st.Size(),
		manifestPath: manifest,
		checkedAt:    now,
	}
	diskPoolCacheMu.Unlock()
	return manifest
}

// sweepDiskSlots frees any slot whose holding lease is gone (e.g. after a
// crash or unclean shutdown), leaving kept slots intact.
func (c *Coordinator) sweepDiskSlots() bool {
	if c.State.DiskPool == nil {
		return false
	}
	live := map[string]bool{}
	for _, x := range c.State.Leases {
		live[x.ID] = true
	}
	changed := false
	for _, s := range c.State.DiskPool.Slots {
		if s.State == "held" && (s.Lease == "" || !live[s.Lease]) {
			s.State, s.Lease, s.Agent, s.Since, s.KeptAt = "cleaning", "", "", 0, 0
			c.slotsToClean.Store(true)
			changed = true
		}
	}
	if changed {
		c.stateGen++
	}
	return changed
}

// cleanDiskSlots empties the slots being cleaned and frees them. A slot can
// hold a huge tree, so it is emptied without the lock, and in the service on
// a goroutine of its own, one at a time.
func (c *Coordinator) cleanDiskSlots() {
	c.slotsToClean.Store(false)
	if !c.cleaningSlots.CompareAndSwap(false, true) {
		return
	}
	work := func() {
		defer c.cleaningSlots.Store(false)
		for {
			c.mu.Lock()
			name, path := "", ""
			if pool := c.State.DiskPool; pool != nil {
				for _, s := range pool.Slots {
					if s.State == "cleaning" {
						name, path = s.Name, s.Path
						break
					}
				}
				if path != "" && !safeSlotPath(pool.Path, name, path) {
					path = ""
				}
			}
			c.mu.Unlock()
			if name == "" {
				return
			}
			if path != "" && c.emptySlot != nil {
				if err := c.emptySlot(path); err != nil {
					c.stderr("agent-coord: disk-pool clean %s: %v", path, err)
				}
			}
			c.mu.Lock()
			if pool := c.State.DiskPool; pool != nil {
				for _, s := range pool.Slots {
					if s.Name == name && s.State == "cleaning" {
						s.State = "free"
						c.stateGen++
					}
				}
			}
			c.admit()
			c.save()
			c.mu.Unlock()
		}
	}
	if c.resizeAsync {
		go work()
	} else {
		work()
	}
}

// slotTrash starts the names of directories in a slot that hold what was
// there before its lease, until it is deleted.
const slotTrash = ".agent-coord-trash-"

// setSlotAside moves whatever a free slot holds (nothing, unless someone
// wrote there by hand) out of the new lease's way, and deletes it outside
// the lock.
func (c *Coordinator) setSlotAside(s *DiskSlot, leaseID string) {
	if c.State.DiskPool == nil || !safeSlotPath(c.State.DiskPool.Path, s.Name, s.Path) {
		return
	}
	entries, err := os.ReadDir(s.Path)
	if err != nil || len(entries) == 0 {
		return
	}
	trash := filepath.Join(s.Path, slotTrash+leaseID)
	if err := os.Mkdir(trash, 0o700); err != nil {
		c.stderr("agent-coord: disk-pool clean %s: %v", s.Path, err)
		return
	}
	for _, e := range entries {
		if err := os.Rename(filepath.Join(s.Path, e.Name()), filepath.Join(trash, e.Name())); err != nil {
			c.stderr("agent-coord: disk-pool clean %s: %v", s.Path, err)
		}
	}
	if c.resizeAsync {
		go removeTree(trash)
	} else {
		removeTree(trash)
	}
}

// validateDiskSlotRequest checks whether req's --disk-slot request can ever be
// satisfied by the configured pool (returns "" when valid).
func (c *Coordinator) validateDiskSlotRequest(size int64, slotName string) string {
	if size == 0 && slotName == "" {
		return ""
	}
	c.reloadDiskPoolForce()
	if c.State.DiskPool == nil || len(c.State.DiskPool.Slots) == 0 {
		return "no disk pool configured (run: sudo-session run -- agent-coord disk-pool setup --fs xfs|btrfs|zfs --path DIR --slots \"4x50G,4x200G\")"
	}
	if slotName != "" {
		for _, s := range c.State.DiskPool.Slots {
			if s.Name == slotName {
				return ""
			}
		}
		return fmt.Sprintf("unknown disk slot %s", slotName)
	}
	var largest int64
	for _, s := range c.State.DiskPool.Slots {
		if s.Size > largest {
			largest = s.Size
		}
	}
	if size > largest {
		return fmt.Sprintf("--disk-slot %s exceeds the largest pool slot (%s)", human(float64(size)), human(float64(largest)))
	}
	return ""
}

// pickDiskSlot returns the slot req would take right now (smallest free slot
// >= DiskSlotSize, or the specific DiskSlotReq if free/kept), or (nil, reason).
func (c *Coordinator) pickDiskSlot(req *Lease) (*DiskSlot, string) {
	if req.DiskSlotSize == 0 && req.DiskSlotReq == "" {
		return nil, ""
	}
	if c.State.DiskPool == nil {
		c.reloadDiskPool()
	}
	pool := c.State.DiskPool
	if pool == nil || len(pool.Slots) == 0 {
		return nil, "no disk pool configured"
	}
	if req.DiskSlotReq != "" {
		for _, s := range pool.Slots {
			if s.Name == req.DiskSlotReq {
				if s.State == "free" || s.State == "kept" {
					return s, ""
				}
				if s.State == "cleaning" {
					return nil, fmt.Sprintf("disk slot %s is being emptied", s.Name)
				}
				return nil, fmt.Sprintf("disk slot %s is held by %s (%s)", s.Name, s.Lease, s.Agent)
			}
		}
		return nil, fmt.Sprintf("unknown disk slot %s", req.DiskSlotReq)
	}
	var best *DiskSlot
	qualifying, held, kept, cleaning := 0, 0, 0, 0
	for _, s := range pool.Slots {
		if s.Size < req.DiskSlotSize {
			continue
		}
		qualifying++
		switch s.State {
		case "free":
			if best == nil || s.Size < best.Size {
				best = s
			}
		case "held":
			held++
		case "kept":
			kept++
		case "cleaning":
			cleaning++
		}
	}
	if best != nil {
		return best, ""
	}
	if qualifying == 0 {
		return nil, fmt.Sprintf("no disk slot >= %s in pool", human(float64(req.DiskSlotSize)))
	}
	emptying := ""
	if cleaning > 0 {
		emptying = fmt.Sprintf("%d being emptied, ", cleaning)
	}
	return nil, fmt.Sprintf("no free disk slot >= %s (%s%d held, %d kept of %d)",
		human(float64(req.DiskSlotSize)), emptying, held, kept, qualifying)
}

// claimDiskSlot assigns a slot to req at grant time, emptying it unless it was
// explicitly reclaimed in "kept" state.
func (c *Coordinator) claimDiskSlot(req *Lease) {
	slot, _ := c.pickDiskSlot(req)
	if slot == nil {
		return
	}
	wasKept := slot.State == "kept" && req.DiskSlotReq == slot.Name
	if !wasKept {
		c.setSlotAside(slot, req.ID)
	}
	slot.State = "held"
	slot.Lease = req.ID
	slot.Agent = req.Agent
	slot.Since = c.now()
	slot.KeptAt = 0
	req.DiskSlot = slot.Name
	req.DiskSlotPath = slot.Path
}

// releaseDiskSlot transitions x's slot to "kept" (when x.DiskSlotKeep &&
// granted) or has it emptied (cleanDiskSlots) and then freed.
func (c *Coordinator) releaseDiskSlot(x *Lease, wasGranted bool) {
	if x.DiskSlot == "" || c.State.DiskPool == nil {
		return
	}
	for _, s := range c.State.DiskPool.Slots {
		if s.Name == x.DiskSlot && s.Lease == x.ID {
			if wasGranted && x.DiskSlotKeep {
				s.State = "kept"
				s.Lease = ""
				s.Agent = x.Agent
				s.KeptAt = c.now()
			} else {
				s.State, s.Lease, s.Agent, s.Since, s.KeptAt = "cleaning", "", "", 0, 0
				c.slotsToClean.Store(true)
			}
			return
		}
	}
}

func (c *Coordinator) diskSlotSizeOf(name string) int64 {
	if c.State.DiskPool == nil || name == "" {
		return 0
	}
	for _, s := range c.State.DiskPool.Slots {
		if s.Name == name {
			return s.Size
		}
	}
	return 0
}

func (c *Coordinator) diskPoolStatus() any {
	c.reloadDiskPool()
	if c.State.DiskPool == nil {
		return nil
	}
	return c.State.DiskPool
}

// opDiskPool handles "agent-coord disk-pool status|release".
func (c *Coordinator) opDiskPool(req map[string]any, agent string) reply {
	c.reloadDiskPoolForce()
	action := getStr(req, "action", "status")
	switch action {
	case "status":
		var pool any
		if c.State.DiskPool != nil {
			pool = c.State.DiskPool
		}
		return reply{"disk_pool": pool}
	case "release":
		pool := c.State.DiskPool
		if pool == nil {
			return errorReply("no disk pool configured")
		}
		target := ""
		if truthy(req["slot"]) {
			target = strings.TrimSpace(valueText(req["slot"]))
		}
		all := truthy(req["all"])
		force := truthy(req["force"])
		if target == "" && !all {
			return errorReply("disk-pool release needs a slot name or --all")
		}
		var released []string
		matched := false
		for _, s := range pool.Slots {
			if !all && s.Name != target {
				continue
			}
			matched = true
			if s.State != "kept" {
				if !all {
					return errorReply("disk slot %s is %s (only kept slots can be released here)", s.Name, s.State)
				}
				continue
			}
			if s.Agent != "" && s.Agent != agent && !force {
				if !all {
					return errorReply("disk slot %s is kept by %s; --force to release it", s.Name, s.Agent)
				}
				continue
			}
			s.State, s.Lease, s.Agent, s.Since, s.KeptAt = "cleaning", "", "", 0, 0
			c.slotsToClean.Store(true)
			released = append(released, s.Name)
		}
		if !all && !matched {
			return errorReply("unknown disk slot %s", target)
		}
		return reply{"released": orEmpty(released)}
	default:
		return errorReply("unknown disk_pool action %s", quoteText(action))
	}
}
