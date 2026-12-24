package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rogpeppe/go-internal/testscript"
)

func TestMain(m *testing.M) {
	testscript.Main(m, map[string]func(){
		"gorelo": func() { os.Exit(run()) },
	})
}

// TestScript is the CLI's primary end-to-end suite. It is deliberately not
// tagged as an integration test — the scripts under testdata/script are the
// package's main tests and run by default.
func TestScript(t *testing.T) {
	// Share the build cache even when HOME changes for each script.
	cache := os.Getenv("GOCACHE")
	if cache == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			t.Fatal(err)
		}
		cache = filepath.Join(dir, "go-build")
	}
	testscript.Run(t, testscript.Params{
		Dir: "testdata/script",
		Setup: func(env *testscript.Env) error {
			// Keep the parent's workspace and unrelated environment out of
			// script commands and testscript's verbose environment dumps.
			for _, key := range []string{"GOROOT", "GOMAXPROCS", "CGO_ENABLED", "CC", "CXX", "SystemRoot", "LocalAppData", "USERPROFILE", "PATHEXT"} {
				if value, ok := os.LookupEnv(key); ok {
					env.Setenv(key, value)
				}
			}
			env.Setenv("GOCACHE", cache)
			env.Setenv("HOME", filepath.Join(env.WorkDir, "home"))
			env.Setenv("GOPATH", filepath.Join(env.WorkDir, "gopath"))
			return nil
		},
	})
}

func TestOutputFailure(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	r, w := io.Pipe()
	r.Close()
	defer w.Close()
	if code := runCLI([]string{"help"}, w, &stderr); code == 0 || !strings.Contains(stderr.String(), "writing output") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}
