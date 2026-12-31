// Command local-reset is the destructive half of make reset. Only the original
// checkout layout can be reset. External keys may still protect old backups.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/akz142857/Halro/internal/app"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/store/lock"
)

func main() {
	if err := reset(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func reset(args []string) error {
	refused := errors.New("reset refused: only a verified legacy ./data and ./master.key pair is supported; retire other instances and historical keys separately")
	if len(args) != 4 || args[3] != "RESET" {
		return refused
	}
	cfg, err := config.Load(args[0], config.LoadOptions{})
	if err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	data := filepath.Join(dir, "data")
	key := filepath.Join(dir, "master.key")
	if cfg.Replication != nil || cfg.Storage.MasterKey.Mode != config.MasterKeyModeFile || cfg.Storage.MasterKey.File != key || cfg.Storage.DataDir != data || cfg.Storage.MetadataFile != "halro.db" {
		return refused
	}
	for i, want := range []string{filepath.Join(dir, "config.yaml"), data, key} {
		path, err := filepath.Abs(args[i])
		if err != nil || path != want {
			return refused
		}
		info, err := os.Lstat(path)
		if err != nil || (i == 1 && !info.IsDir()) || (i != 1 && (!info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1)) {
			return refused
		}
	}
	// Block new writers while doctor holds the read-only instance lock and until
	// cleanup is complete. A running instance makes doctor fail.
	guard, err := lock.AcquireInitialization(data)
	if err != nil {
		return err
	}
	defer guard.Close()
	report, err := app.Doctor(context.Background(), cfg)
	if err != nil || !report.Healthy || report.VaultStatus != "verified" {
		return refused
	}
	if err := os.RemoveAll(data); err != nil {
		return err
	}
	return os.Remove(key)
}
