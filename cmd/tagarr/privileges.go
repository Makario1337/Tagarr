package main

import (
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"

	"tagarr/internal/config"
)

// dropPrivileges implements the *arr-style PUID/PGID convention without an init system: when started as root
// with PUID/PGID set, chown the config directory and switch to that user before touching any state.
func dropPrivileges(cfg *config.Config, log *slog.Logger) error {
	if os.Geteuid() != 0 {
		if cfg.PUID >= 0 && cfg.PUID != os.Geteuid() {
			log.Warn("PUID is set but the process is not root; running as current user", "uid", os.Geteuid())
		}
		return nil
	}
	if cfg.PUID < 0 && cfg.PGID < 0 {
		log.Warn("running as root; set PUID/PGID to run as an unprivileged user")
		return nil
	}
	uid, gid := cfg.PUID, cfg.PGID
	if uid < 0 {
		uid = 0
	}
	if gid < 0 {
		gid = uid
	}
	if err := os.MkdirAll(cfg.ConfigDir, 0o750); err != nil {
		return fmt.Errorf("config dir: %w", err)
	}
	err := filepath.WalkDir(cfg.ConfigDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, gid)
	})
	if err != nil {
		return fmt.Errorf("chown %s: %w", cfg.ConfigDir, err)
	}
	// Order matters: groups and gid first, uid last. Go applies these to all threads on Linux.
	if err := syscall.Setgroups([]int{gid}); err != nil {
		return fmt.Errorf("setgroups: %w", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("setgid: %w", err)
	}
	if err := syscall.Setuid(uid); err != nil {
		return fmt.Errorf("setuid: %w", err)
	}
	log.Info("dropped privileges", "uid", uid, "gid", gid)
	return nil
}
