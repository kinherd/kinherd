// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"kinherd.dev/hub/server/internal/store"
)

// A fresh store costs ~25 ms, almost all of it SQLite syncs while the schema and migrations run; reopening a
// migrated database costs ~2 ms. newEnv therefore opens a copy of one database migrated once per test binary.
// store.Open still runs on the copy (its migrations find nothing to do), and the store package's own tests keep
// migrating fresh databases.
var tmpl struct {
	once sync.Once
	dir  string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if tmpl.dir != "" {
		os.RemoveAll(tmpl.dir)
	}
	os.Exit(code)
}

func templateDB() (string, error) {
	tmpl.once.Do(func() {
		if tmpl.dir, tmpl.err = os.MkdirTemp("", "kinherd-store-template-"); tmpl.err != nil {
			return
		}
		st, err := store.Open(filepath.Join(tmpl.dir, "hub.db"), "")
		if err != nil {
			tmpl.err = err
			return
		}
		if tmpl.err = st.Close(); tmpl.err != nil {
			return
		}
		// Closing the last connection checkpoints the WAL into hub.db; a non-empty -wal would mean the copy misses data.
		if fi, err := os.Stat(filepath.Join(tmpl.dir, "hub.db-wal")); err == nil && fi.Size() > 0 {
			tmpl.err = fmt.Errorf("template database left a %d-byte WAL", fi.Size())
		}
	})
	return filepath.Join(tmpl.dir, "hub.db"), tmpl.err
}

// migratedStore opens a private copy of the migrated template database.
func migratedStore(t *testing.T) *store.Store {
	t.Helper()
	src, err := templateDB()
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "hub.db")
	if err := copyFile(src, dst); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dst, "")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
