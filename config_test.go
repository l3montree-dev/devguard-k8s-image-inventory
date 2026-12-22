package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ckotzbauer/libstandard"
	"github.com/stretchr/testify/assert"
)

func TestIgnoreNamespacesConfig(t *testing.T) {
	read := func(t *testing.T, file string, args ...string) []string {
		cmd := newRootCmd()
		assert.NoError(t, cmd.ParseFlags(args))
		cfg := &Config{}
		assert.NoError(t, libstandard.Read(cfg, cmd.Flags(), file, libstandard.DefaultFileConfig{}))
		return cfg.IgnoreNamespaces
	}

	t.Run("flag", func(t *testing.T) {
		assert.Equal(t, []string{"a", "b"}, read(t, "", "--ignoreNamespaces=a,b"))
	})

	t.Run("env", func(t *testing.T) {
		t.Setenv("SBOM_IGNORE_NAMESPACES", "a,b")
		assert.Equal(t, []string{"a", "b"}, read(t, ""))
	})

	t.Run("yaml", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "config.yaml")
		assert.NoError(t, os.WriteFile(file, []byte("ignoreNamespaces:\n  - a\n  - b\n"), 0o600))
		assert.Equal(t, []string{"a", "b"}, read(t, file))
	})
}
