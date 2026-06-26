// Package config parses the JSON environment spec the user passes to
// create-environment and applies per-key defaults.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/dianwen/kata/cli/internal/apitypes"
)

const (
	defaultCPUs   = 2
	defaultMemory = "2048M"
	// defaultDisk is a modest floor; the real minimum (the rootfs image's
	// size — disk is increase-only) is enforced here for local ext4 images
	// and server-side at create for everything else.
	defaultDisk = "2048M"
)

// Spec is the parsed environment config: the environment name, the guest
// image, and instance sizing. `name`, `kernel`, and `rootfs` are required;
// `cpus`, `memory`, and `disk` default.
type Spec struct {
	// Name is the environment name (required).
	Name string `json:"name"`
	// CPUs is the vCPU count (default 2).
	CPUs int64 `json:"cpus"`
	// Memory is the guest RAM as a human string, e.g. "2048M" or "4G"
	// (default "2048M").
	Memory string `json:"memory"`
	// Disk is the instance's rootfs size, e.g. "8G" (default "2048M";
	// increase-only — at least the rootfs image's size).
	Disk string `json:"disk"`
	// Kernel is the guest kernel (required): an HTTP(S) URL the server
	// fetches itself, or a path on this machine (uploaded by the CLI;
	// relative paths resolve against the config file's directory).
	Kernel string `json:"kernel"`
	// Rootfs likewise is the base rootfs image (required), an ext4 or
	// squashfs file (squashfs is converted server-side).
	Rootfs string `json:"rootfs"`
}

// Load reads and validates the environment spec at path, applying defaults
// for omitted keys.
func Load(path string) (*Spec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}

	spec := &Spec{CPUs: defaultCPUs, Memory: defaultMemory}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(spec); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	// Disk defaults after decoding (not via a preset the decode would
	// overwrite) so the rootfs-floor error below can say whether the user
	// chose the failing value or we defaulted it.
	diskDefaulted := spec.Disk == ""
	if diskDefaulted {
		spec.Disk = defaultDisk
	}

	if spec.Name == "" {
		return nil, fmt.Errorf("%s: \"name\" (the environment name) is required", path)
	}
	if !apitypes.ValidName(spec.Name) {
		return nil, fmt.Errorf("%s: \"name\" must be lowercase alphanumeric/hyphens, max 32 chars", path)
	}
	if spec.CPUs < 1 {
		return nil, fmt.Errorf("%s: \"cpus\" must be at least 1", path)
	}
	if _, err := ParseSize(spec.Memory); err != nil {
		return nil, fmt.Errorf("%s: memory: %w", path, err)
	}
	if _, err := ParseSize(spec.Disk); err != nil {
		return nil, fmt.Errorf("%s: disk: %w", path, err)
	}
	if spec.Kernel == "" {
		return nil, fmt.Errorf("%s: \"kernel\" (an HTTP(S) URL or a file on this machine) is required", path)
	}
	if spec.Rootfs == "" {
		return nil, fmt.Errorf("%s: \"rootfs\" (an HTTP(S) URL or a file on this machine) is required", path)
	}
	if spec.Kernel, err = resolveSource(spec.Kernel, filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("%s: kernel: %w", path, err)
	}
	if spec.Rootfs, err = resolveSource(spec.Rootfs, filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("%s: rootfs: %w", path, err)
	}
	if err := validateDiskCoversRootfs(spec, path, diskDefaulted); err != nil {
		return nil, err
	}
	return spec, nil
}

// validateDiskCoversRootfs rejects a disk smaller than a local ext4 rootfs
// image up front: the server enforces the same floor (disk is increase-only),
// but only once the create request is in flight — the instance would just
// land in failed. A squashfs source converts server-side to a size not
// knowable here and a URL source isn't local at all, so those rely on the
// server's check.
func validateDiskCoversRootfs(spec *Spec, path string, diskDefaulted bool) error {
	baseMiB, ok := ext4SizeMiB(spec.Rootfs)
	if !ok || spec.DiskMiB() >= baseMiB {
		return nil
	}
	disk := fmt.Sprintf("\"disk\" (%s)", spec.Disk)
	if diskDefaulted {
		disk = fmt.Sprintf("\"disk\" (omitted, defaulting to %s)", defaultDisk)
	}
	return fmt.Errorf("%s: %s is smaller than the rootfs image %s (%d MiB) — disk is increase-only; set \"disk\" to at least \"%dM\"",
		path, disk, spec.Rootfs, baseMiB, baseMiB)
}

// ext4SizeMiB returns the size (in MiB, rounded down, matching the server's
// floor) of the file at source if it is a local ext4 image — used as-is by
// the server, so its file size is the minimum disk. ok=false for URLs,
// squashfs, and anything unreadable or unrecognized.
func ext4SizeMiB(source string) (int64, bool) {
	if IsURL(source) {
		return 0, false
	}
	f, err := os.Open(source)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	// Same magic-byte sniff as the server: "hsqs" at offset 0 is squashfs;
	// 0xEF53 at superblock offset 1080 is ext2/3/4.
	var buf [4]byte
	if _, err := io.ReadFull(f, buf[:]); err != nil || string(buf[:]) == "hsqs" {
		return 0, false
	}
	if _, err := f.ReadAt(buf[:2], 1080); err != nil || buf[0] != 0x53 || buf[1] != 0xEF {
		return 0, false
	}
	info, err := f.Stat()
	if err != nil {
		return 0, false
	}
	return info.Size() >> 20, true
}

// IsURL reports whether an image source is a URL — fetched by the server
// itself. Anything else is a file on this machine, uploaded by the CLI.
func IsURL(source string) bool {
	return strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://")
}

// resolveSource normalizes a kernel/rootfs source: URLs pass through;
// paths get "~" expanded and relative ones anchored at the config file's
// directory (so a spec means the same thing from any working directory),
// then must name an existing file.
func resolveSource(source, configDir string) (string, error) {
	if IsURL(source) {
		return source, nil
	}
	if source == "~" || strings.HasPrefix(source, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		source = filepath.Join(home, strings.TrimPrefix(source, "~"))
	}
	if !filepath.IsAbs(source) {
		source = filepath.Join(configDir, source)
	}
	info, err := os.Stat(source)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory, not an image file", source)
	}
	return source, nil
}

// MemoryMiB returns the spec's memory in MiB.
func (s *Spec) MemoryMiB() int64 {
	mib, _ := ParseSize(s.Memory) // validated in Load
	return mib
}

// DiskMiB returns the spec's rootfs size in MiB.
func (s *Spec) DiskMiB() int64 {
	mib, _ := ParseSize(s.Disk) // validated in Load
	return mib
}

var sizeRe = regexp.MustCompile(`^([0-9]+)\s*([a-zA-Z]+)$`)

// ParseSize converts a human size string ("2048M", "4G", "512MiB") to MiB.
func ParseSize(s string) (int64, error) {
	m := sizeRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("invalid size %q: expected a value like \"2048M\" or \"4G\"", s)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", s, err)
	}
	switch strings.ToLower(m[2]) {
	case "m", "mb", "mib":
		return n, nil
	case "g", "gb", "gib":
		return n * 1024, nil
	default:
		return 0, fmt.Errorf("invalid size unit %q: use M or G", m[2])
	}
}
