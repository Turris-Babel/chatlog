package http

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sjzar/chatlog/internal/chatlog/ctx"
)

func TestNormalizePagination(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		limit        int
		offset       int
		expectLimit  int
		expectOffset int
	}{
		{name: "default", limit: 0, offset: 0, expectLimit: DefaultQueryLimit, expectOffset: 0},
		{name: "negative", limit: -10, offset: -2, expectLimit: DefaultQueryLimit, expectOffset: 0},
		{name: "cap", limit: MaxQueryLimit + 1, offset: 9, expectLimit: MaxQueryLimit, expectOffset: 9},
		{name: "valid", limit: 15, offset: 3, expectLimit: 15, expectOffset: 3},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			limit, offset := normalizePagination(tc.limit, tc.offset)
			if limit != tc.expectLimit || offset != tc.expectOffset {
				t.Fatalf("unexpected pagination, got (%d,%d), want (%d,%d)",
					limit, offset, tc.expectLimit, tc.expectOffset)
			}
		})
	}
}

func TestResolveMediaPath(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	allowedDir := filepath.Join(dataDir, "msg", "attach")
	if err := os.MkdirAll(allowedDir, 0o700); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	allowedFile := filepath.Join(allowedDir, "a.dat")
	if err := os.WriteFile(allowedFile, []byte("ok"), 0o600); err != nil {
		t.Fatalf("write failed: %v", err)
	}

	svc := &Service{
		ctx: &ctx.Context{
			DataDir: dataDir,
		},
	}

	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{name: "allow", path: "/msg/attach/a.dat", wantErr: false},
		{name: "reject traversal", path: "/../etc/passwd", wantErr: true},
		{name: "reject absolute", path: "/etc/passwd", wantErr: true},
		{name: "reject outside whitelist", path: "/tmp/a.dat", wantErr: true},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got, err := svc.resolveMediaPath(tc.path)
			if (err != nil) != tc.wantErr {
				t.Fatalf("resolveMediaPath(%q) err=%v wantErr=%v", tc.path, err, tc.wantErr)
			}
			if !tc.wantErr && got != allowedFile {
				t.Fatalf("resolved path mismatch, got %q want %q", got, allowedFile)
			}
		})
	}

	if runtime.GOOS != "windows" {
		// Symlink pointing outside dataDir should be rejected.
		outside := filepath.Join(t.TempDir(), "secret.dat")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatalf("write outside failed: %v", err)
		}

		linkPath := filepath.Join(dataDir, "msg", "attach", "link.dat")
		if err := os.Symlink(outside, linkPath); err != nil {
			t.Fatalf("symlink failed: %v", err)
		}

		if _, err := svc.resolveMediaPath("/msg/attach/link.dat"); err == nil {
			t.Fatalf("expected symlink escape to be rejected")
		}
	}
}
