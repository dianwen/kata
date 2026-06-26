package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRootfsFormat(t *testing.T) {
	squash := append([]byte("hsqs"), make([]byte, 100)...)
	ext4 := make([]byte, 2048)
	ext4[1080] = 0x53
	ext4[1081] = 0xEF
	junk := make([]byte, 2048)
	for i := range junk {
		junk[i] = 0xAA
	}

	for _, tc := range []struct {
		name, want string
		data       []byte
		wantErr    bool
	}{
		{name: "squashfs", want: "squashfs", data: squash},
		{name: "ext4", want: "ext4", data: ext4},
		{name: "junk", data: junk, wantErr: true},
		{name: "short", data: []byte("hs"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rootfsFormat(writeTemp(t, "img", tc.data))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("got %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestValidDigest(t *testing.T) {
	valid := "sha256:" + strings.Repeat("ab", 32)
	for ref, want := range map[string]bool{
		valid:                                true,
		"sha256:short":                       false,
		strings.Repeat("ab", 32):             false, // missing scheme
		"sha512:" + strings.Repeat("ab", 32): false,
		"https://example.com/vmlinux":        false,
	} {
		if got := ValidDigest(ref); got != want {
			t.Errorf("ValidDigest(%q) = %v, want %v", ref, got, want)
		}
	}
}

func TestPutBlob(t *testing.T) {
	m := New(t.TempDir())
	content := []byte("rootfs bits")
	sum := sha256.Sum256(content)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	if m.HasBlob(digest) {
		t.Fatal("HasBlob true before upload")
	}
	if err := m.PutBlob(digest, bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if !m.HasBlob(digest) {
		t.Fatal("HasBlob false after upload")
	}
	got, err := os.ReadFile(m.blobPath(digest))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("stored blob = %q, want %q", got, content)
	}

	// Content that doesn't hash to the claimed digest is rejected and not stored.
	wrong := "sha256:" + strings.Repeat("00", 32)
	if err := m.PutBlob(wrong, bytes.NewReader(content)); err == nil {
		t.Fatal("PutBlob accepted mismatched content")
	}
	if m.HasBlob(wrong) {
		t.Fatal("mismatched blob was stored")
	}

	if err := m.PutBlob("not-a-digest", bytes.NewReader(content)); err == nil {
		t.Fatal("PutBlob accepted malformed digest")
	}
}

func TestRootfsFloorMiB(t *testing.T) {
	m := New(t.TempDir())
	digestOf := func(data []byte) string {
		sum := sha256.Sum256(data)
		return "sha256:" + hex.EncodeToString(sum[:])
	}

	// An uploaded ext4 blob is used as-is: its size is the floor.
	ext4 := make([]byte, 3<<20)
	ext4[1080] = 0x53
	ext4[1081] = 0xEF
	ext4Digest := digestOf(ext4)
	if err := m.PutBlob(ext4Digest, bytes.NewReader(ext4)); err != nil {
		t.Fatal(err)
	}
	if mib, ok := m.RootfsFloorMiB(ext4Digest); !ok || mib != 3 {
		t.Errorf("ext4 blob floor = %d, %v; want 3, true", mib, ok)
	}

	// A squashfs blob converts to an unknown size — until its conversion
	// is cached, at which point the cached ext4's size is the floor.
	squash := append([]byte("hsqs"), make([]byte, 2048)...)
	squashDigest := digestOf(squash)
	if err := m.PutBlob(squashDigest, bytes.NewReader(squash)); err != nil {
		t.Fatal(err)
	}
	if mib, ok := m.RootfsFloorMiB(squashDigest); ok {
		t.Errorf("unconverted squashfs floor = %d, true; want unknowable", mib)
	}
	if err := os.MkdirAll(m.cacheDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	cached := filepath.Join(m.cacheDir(), "rootfs-"+sourceKey(squashDigest)+".ext4")
	if err := os.WriteFile(cached, make([]byte, 5<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	if mib, ok := m.RootfsFloorMiB(squashDigest); !ok || mib != 5 {
		t.Errorf("converted squashfs floor = %d, %v; want 5, true", mib, ok)
	}

	// A URL source is unknowable until fetched.
	if mib, ok := m.RootfsFloorMiB("https://example.com/rootfs.ext4"); ok {
		t.Errorf("unfetched URL floor = %d, true; want unknowable", mib)
	}
}

func TestResolveKernelDigest(t *testing.T) {
	m := New(t.TempDir())
	content := []byte("vmlinux bits")
	sum := sha256.Sum256(content)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	// Unknown digest: must error.
	if _, err := m.ResolveKernel(context.Background(), digest); err == nil {
		t.Fatal("ResolveKernel resolved a never-uploaded blob")
	}
	if err := m.PutBlob(digest, bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	path, err := m.ResolveKernel(context.Background(), digest)
	if err != nil {
		t.Fatal(err)
	}
	if path != m.blobPath(digest) {
		t.Fatalf("resolved %q, want blob path %q", path, m.blobPath(digest))
	}

	if _, err := m.ResolveKernel(context.Background(), "garbage"); err == nil {
		t.Fatal("ResolveKernel accepted a malformed source")
	}
	if _, err := m.ResolveKernel(context.Background(), ""); err == nil {
		t.Fatal("ResolveKernel accepted an empty source")
	}
}
