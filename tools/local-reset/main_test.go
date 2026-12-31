package main

import (
	"os"
	"testing"

	"github.com/akz142857/Halro/internal/app"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/store/lock"
)

func TestResetOnlyMatchingLegacyInstance(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("config.yaml", config.FirstRunTemplate(), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("config.yaml", config.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	args := []string{"config.yaml", "./data", "./master.key", "RESET"}
	for _, a := range [][]string{{"config.yaml", "./data", "other.key", "RESET"}, {"config.yaml", "other", "master.key", "RESET"}, args[:3]} {
		if reset(a) == nil {
			t.Fatal("unsafe reset accepted")
		}
	}
	held, err := lock.Acquire(cfg.Storage.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if reset(args) == nil {
		t.Fatal("live instance reset")
	}
	held.Close()
	if err := reset(args); err != nil {
		t.Fatal(err)
	}
}
