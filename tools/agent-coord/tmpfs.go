package main

// Optional size-capped tmpfs as a lease's private TMPDIR on Linux (#13).
//
// Mounting a tmpfs without root requires a user+mount namespace, so run
// wraps the command inside its scope (or detached service) with bubblewrap
// (bwrap 0.10+, which added --size). The kernel charges tmpfs pages to the
// scope's memory cgroup, so MemoryMax already bounds them; --tmpfs > --mem is
// refused. Because user namespaces disable setuid (including sudo) and map
// other users' files to nobody, --tmpfs is opt-in and falls back to the
// regular private temp directory with a warning when bwrap is unavailable or
// restricted (e.g. Ubuntu's AppArmor userns profile).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type tmpfsProbeRecord struct {
	Path    string `json:"path"`
	MtimeNS int64  `json:"mtime_ns"`
	Size    int64  `json:"size"`
	BootID  string `json:"boot_id"`
	UID     int    `json:"uid"`
	OK      bool   `json:"ok"`
	Reason  string `json:"reason,omitempty"`
}

// Hooks replaceable in unit tests.
var (
	tmpfsLookPath = exec.LookPath
	tmpfsStat     = os.Stat
	tmpfsBootID   = func() string {
		data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}
	tmpfsRunProbe = func(bwrapPath string, uid, gid int, probeDir string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		argv := bwrapArgv(bwrapPath, uid, gid, MiB, probeDir, []string{"true"})
		out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg != "" {
				return fmt.Errorf("%s", firstLine(msg))
			}
			return err
		}
		return nil
	}
)

func firstLine(s string) string {
	if line, _, ok := strings.Cut(s, "\n"); ok {
		return strings.TrimSpace(line)
	}
	return s
}

func bwrapArgv(bwrapPath string, uid, gid int, size int64, mountDir string, command []string) []string {
	argv := make([]string, 0, 14+len(command))
	argv = append(argv,
		bwrapPath,
		"--unshare-user",
		"--uid", strconv.Itoa(uid),
		"--gid", strconv.Itoa(gid),
		"--dev-bind", "/", "/",
		"--size", strconv.FormatInt(size, 10),
		"--tmpfs", mountDir,
		"--",
	)
	return append(argv, command...)
}

func tmpfsProbeCachePath() string {
	return filepath.Join(stateDir(), "tmpfs-probe.json")
}

func readTmpfsProbeCache(path string) (tmpfsProbeRecord, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return tmpfsProbeRecord{}, false
	}
	var rec tmpfsProbeRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return tmpfsProbeRecord{}, false
	}
	return rec, true
}

func writeTmpfsProbeCache(path string, rec tmpfsProbeRecord) {
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	tmp := path + fmt.Sprintf(".%d.tmp", os.Getpid())
	if os.WriteFile(tmp, append(data, '\n'), 0o600) == nil {
		if os.Rename(tmp, path) != nil {
			_ = os.Remove(tmp)
		}
	}
}

// probeTmpfs checks whether bubblewrap can mount a size-capped tmpfs on this
// host, caching the verdict per (bwrap binary, mtime, size, boot_id, uid).
func probeTmpfs() (string, error) {
	bwrapPath, err := tmpfsLookPath("bwrap")
	if err != nil {
		return "", errors.New("bwrap not found in PATH")
	}
	info, err := tmpfsStat(bwrapPath)
	if err != nil {
		return "", err
	}
	uid, gid := os.Getuid(), os.Getgid()
	bootID := tmpfsBootID()
	cachePath := tmpfsProbeCachePath()
	if cached, ok := readTmpfsProbeCache(cachePath); ok &&
		cached.Path == bwrapPath &&
		cached.MtimeNS == info.ModTime().UnixNano() &&
		cached.Size == info.Size() &&
		cached.BootID == bootID &&
		cached.UID == uid {
		if cached.OK {
			return bwrapPath, nil
		}
		if cached.Reason != "" {
			return "", errors.New(cached.Reason)
		}
		return "", errors.New("bwrap tmpfs probe failed")
	}

	probeDir, err := os.MkdirTemp("", "agent-coord-tmpfs-probe-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(probeDir)
	_ = os.Chmod(probeDir, 0o700)

	probeErr := tmpfsRunProbe(bwrapPath, uid, gid, probeDir)
	rec := tmpfsProbeRecord{
		Path:    bwrapPath,
		MtimeNS: info.ModTime().UnixNano(),
		Size:    info.Size(),
		BootID:  bootID,
		UID:     uid,
		OK:      probeErr == nil,
	}
	if probeErr != nil {
		rec.Reason = probeErr.Error()
	}
	writeTmpfsProbeCache(cachePath, rec)
	if probeErr != nil {
		return "", probeErr
	}
	return bwrapPath, nil
}

// wrapTmpfs wraps command with bwrap --size/--tmpfs mounted on privateDir/tmp
// (leaving privateDir itself free for jobserver FIFOs) and updates TMPDIR, TMP
// and TEMP in env. On unsupported platforms or probe failure it returns the
// original command and env along with a warning message.
func wrapTmpfs(command, env []string, privateDir string, size int64) ([]string, []string, string) {
	if size <= 0 {
		return command, env, ""
	}
	if goos != "linux" {
		return command, env, "--tmpfs is Linux-only; using the private temp directory"
	}
	if privateDir == "" {
		return command, env, "--tmpfs needs a private temp directory; using the usual temp directory"
	}
	bwrapPath, err := probeTmpfs()
	if err != nil {
		return command, env, fmt.Sprintf("--tmpfs unavailable (%v); using the private temp directory", err)
	}
	mountDir := filepath.Join(privateDir, "tmp")
	if err := os.Mkdir(mountDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return command, env, fmt.Sprintf("--tmpfs could not create %s (%v); using the private temp directory", mountDir, err)
	}
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		env = setEnv(env, key, mountDir)
	}
	return bwrapArgv(bwrapPath, os.Getuid(), os.Getgid(), size, mountDir, command), env, ""
}
