package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "env.json")
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// images is the required kernel/rootfs pair, as URL sources so no local
// files are needed.
const images = `"kernel": "https://example.com/vmlinux", "rootfs": "https://example.com/rootfs.ext4"`

func TestLoadDefaults(t *testing.T) {
	spec, err := Load(writeConfig(t, `{"name": "demo", `+images+`}`))
	if err != nil {
		t.Fatal(err)
	}
	if spec.Name != "demo" || spec.CPUs != 2 || spec.MemoryMiB() != 2048 || spec.DiskMiB() != 2048 {
		t.Errorf("got %+v (mem %d, disk %d MiB), want demo/2/2048/2048", spec, spec.MemoryMiB(), spec.DiskMiB())
	}
}

func TestLoadFull(t *testing.T) {
	spec, err := Load(writeConfig(t, `{"name": "demo", "cpus": 4, "memory": "4G", "disk": "8G", `+images+`}`))
	if err != nil {
		t.Fatal(err)
	}
	if spec.CPUs != 4 || spec.MemoryMiB() != 4096 || spec.DiskMiB() != 8192 {
		t.Errorf("got cpus=%d mem=%d disk=%d, want 4/4096/8192", spec.CPUs, spec.MemoryMiB(), spec.DiskMiB())
	}
}

func TestLoadImageSources(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "vmlinux"), []byte("kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "env.json")
	contents := `{"name": "demo", "kernel": "./vmlinux", "rootfs": "https://example.com/rootfs.squashfs"}`
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}

	spec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "vmlinux"); spec.Kernel != want {
		t.Errorf("kernel = %q, want %q (relative paths anchor at the config dir)", spec.Kernel, want)
	}
	if want := "https://example.com/rootfs.squashfs"; spec.Rootfs != want {
		t.Errorf("rootfs = %q, want URL passed through %q", spec.Rootfs, want)
	}
}

func TestLoadErrors(t *testing.T) {
	for name, contents := range map[string]string{
		"missing name":        `{"cpus": 2, ` + images + `}`,
		"bad name":            `{"name": "Demo!", ` + images + `}`,
		"unknown key":         `{"name": "demo", "image": "other", ` + images + `}`,
		"bad memory":          `{"name": "demo", "memory": "lots", ` + images + `}`,
		"bad disk":            `{"name": "demo", "disk": "huge", ` + images + `}`,
		"zero cpus":           `{"name": "demo", "cpus": 0, ` + images + `}`,
		"not json":            `name = "demo"`,
		"no kernel":           `{"name": "demo", "rootfs": "https://example.com/rootfs.ext4"}`,
		"no rootfs":           `{"name": "demo", "kernel": "https://example.com/vmlinux"}`,
		"kernel file missing": `{"name": "demo", "kernel": "./no-such-vmlinux", "rootfs": "https://example.com/rootfs.ext4"}`,
		"rootfs file missing": `{"name": "demo", "kernel": "https://example.com/vmlinux", "rootfs": "/no/such/rootfs.ext4"}`,
	} {
		if _, err := Load(writeConfig(t, contents)); err == nil {
			t.Errorf("%s: expected error, got none", name)
		}
	}
}

// writeRootfs creates a sparse fake rootfs image of sizeMiB. ext4 images
// carry the 0xEF53 magic at superblock offset 1080; squashfs ones "hsqs"
// at offset 0 — same sniff the server uses.
func writeRootfs(t *testing.T, format string, sizeMiB int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rootfs."+format)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	switch format {
	case "ext4":
		if _, err := f.WriteAt([]byte{0x53, 0xEF}, 1080); err != nil {
			t.Fatal(err)
		}
	case "squashfs":
		if _, err := f.Write([]byte("hsqs")); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Truncate(sizeMiB << 20); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadDiskCoversRootfs(t *testing.T) {
	ext4 := writeRootfs(t, "ext4", 3072)

	for name, tc := range map[string]struct {
		rootfs, disk string
		wantErr      bool
	}{
		"disk below local ext4":     {ext4, `"disk": "2G",`, true},
		"disk omitted, below ext4":  {ext4, ``, true},
		"disk exactly rootfs size":  {ext4, `"disk": "3072M",`, false},
		"disk above rootfs size":    {ext4, `"disk": "4G",`, false},
		"squashfs not checked here": {writeRootfs(t, "squashfs", 3072), `"disk": "2G",`, false},
	} {
		t.Run(name, func(t *testing.T) {
			contents := `{"name": "demo", ` + tc.disk + ` "kernel": "https://example.com/vmlinux", "rootfs": ` + strconv.Quote(tc.rootfs) + `}`
			_, err := Load(writeConfig(t, contents))
			if tc.wantErr && err == nil {
				t.Fatal("expected error, got none")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr && !strings.Contains(err.Error(), `"3072M"`) {
				t.Errorf("error %q does not suggest the minimum disk", err)
			}
		})
	}
}

func TestParseSize(t *testing.T) {
	cases := map[string]int64{
		"2048M": 2048, "4G": 4096, "512MiB": 512, "1GiB": 1024, "8gb": 8192,
	}
	for in, want := range cases {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
}
