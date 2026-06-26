// Package image manages the guest kernel and rootfs images under
// <dataDir>/images/. Every environment names its own kernel and rootfs per
// create request: a URL (fetched and cached here) or a CLI-uploaded blob
// (content-addressed under images/blobs/). Per-instance rootfs clones are
// copy-on-write where the filesystem allows.
package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// rootfsSizeMiB is the minimum ext4 size a squashfs is unpacked into;
// images whose contents exceed it get their content size plus headroom
// (convertToExt4).
const rootfsSizeMiB = 2048

// Manager stores uploaded image blobs, resolves per-environment image
// sources, and produces per-instance rootfs clones.
type Manager struct {
	imagesDir string

	// resolveMu serializes source resolution so concurrent creates sharing
	// a source can't race the fetch/convert. Distinct sources serialize
	// too — acceptable at this scale.
	resolveMu sync.Mutex
}

// New returns a Manager storing images under dataDir/images.
func New(dataDir string) *Manager {
	return &Manager{imagesDir: filepath.Join(dataDir, "images")}
}

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidDigest reports whether ref is a well-formed "sha256:<hex>" blob name.
func ValidDigest(ref string) bool {
	return digestRe.MatchString(ref)
}

// IsURL reports whether an image source is an HTTP(S) URL.
func IsURL(source string) bool {
	return strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://")
}

func (m *Manager) blobsDir() string { return filepath.Join(m.imagesDir, "blobs") }
func (m *Manager) cacheDir() string { return filepath.Join(m.imagesDir, "cache") }

// blobPath is where the uploaded blob named by digest lives.
func (m *Manager) blobPath(digest string) string {
	return filepath.Join(m.blobsDir(), strings.Replace(digest, ":", "-", 1))
}

// HasBlob reports whether the blob named by digest has been uploaded.
func (m *Manager) HasBlob(digest string) bool {
	if !ValidDigest(digest) {
		return false
	}
	_, err := os.Stat(m.blobPath(digest))
	return err == nil
}

// PutBlob stores r as the blob named by digest, verifying the content
// hashes to it. Idempotent: re-uploading an existing blob replaces it with
// identical bytes.
func (m *Manager) PutBlob(digest string, r io.Reader) error {
	if !ValidDigest(digest) {
		return fmt.Errorf("invalid digest %q: want sha256:<64 hex chars>", digest)
	}
	if err := os.MkdirAll(m.blobsDir(), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(m.blobsDir(), "upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), r); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != digest {
		return fmt.Errorf("content hashes to %s, not %s", got, digest)
	}
	// CreateTemp's 0600 would be unreadable for the jailed (unprivileged)
	// firecracker once a blob kernel is linked into a chroot; match the
	// 0644 that downloaded artifacts get.
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), m.blobPath(digest))
}

// sourceKey is the cache key for an image source: stable, short, and
// filename-safe.
func sourceKey(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:8])
}

// ResolveKernel returns the host path of the kernel image for source:
// "sha256:<hex>" is an uploaded blob (used in place), an HTTP(S) URL is
// fetched once and cached by URL.
func (m *Manager) ResolveKernel(ctx context.Context, source string) (string, error) {
	m.resolveMu.Lock()
	defer m.resolveMu.Unlock()

	switch {
	case ValidDigest(source):
		path := m.blobPath(source)
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("kernel blob %s has not been uploaded", source)
		}
		return path, nil
	case IsURL(source):
		dst := filepath.Join(m.cacheDir(), "kernel-"+sourceKey(source))
		if _, err := os.Stat(dst); err == nil {
			return dst, nil
		}
		if err := os.MkdirAll(m.cacheDir(), 0o755); err != nil {
			return "", err
		}
		slog.Info("fetching kernel", "source", source)
		if err := download(ctx, source, dst); err != nil {
			return "", fmt.Errorf("fetching kernel: %w", err)
		}
		return dst, nil
	default:
		return "", fmt.Errorf("invalid kernel source %q: want an HTTP(S) URL or sha256:<hex> digest", source)
	}
}

// ResolveRootfs returns the host path of the ext4 base rootfs for source:
// an uploaded blob ("sha256:<hex>") or fetched URL, converted from squashfs
// to ext4 if needed, cached under images/cache/.
func (m *Manager) ResolveRootfs(ctx context.Context, source string) (string, error) {
	m.resolveMu.Lock()
	defer m.resolveMu.Unlock()

	switch {
	case ValidDigest(source):
		blob := m.blobPath(source)
		if _, err := os.Stat(blob); err != nil {
			return "", fmt.Errorf("rootfs blob %s has not been uploaded", source)
		}
		return m.ext4From(ctx, blob, source)
	case IsURL(source):
		dst := filepath.Join(m.cacheDir(), "rootfs-"+sourceKey(source)+".ext4")
		if _, err := os.Stat(dst); err == nil {
			return dst, nil
		}
		if err := os.MkdirAll(m.cacheDir(), 0o755); err != nil {
			return "", err
		}
		tmp := dst + ".src"
		slog.Info("fetching rootfs", "source", source)
		if err := download(ctx, source, tmp); err != nil {
			return "", fmt.Errorf("fetching rootfs: %w", err)
		}
		defer os.Remove(tmp)
		format, err := rootfsFormat(tmp)
		if err != nil {
			return "", fmt.Errorf("inspecting rootfs: %w", err)
		}
		if format == "ext4" {
			return dst, os.Rename(tmp, dst)
		}
		slog.Info("converting rootfs squashfs → ext4", "source", source)
		if err := m.convertToExt4(ctx, tmp, dst); err != nil {
			return "", fmt.Errorf("converting rootfs: %w", err)
		}
		return dst, nil
	default:
		return "", fmt.Errorf("invalid rootfs source %q: want an HTTP(S) URL or sha256:<hex> digest", source)
	}
}

// ext4From returns an ext4 base image for the file at src: ext4 is used in
// place (clone sources are read-only), squashfs is converted once into the
// cache.
func (m *Manager) ext4From(ctx context.Context, src, source string) (string, error) {
	format, err := rootfsFormat(src)
	if err != nil {
		return "", fmt.Errorf("inspecting rootfs: %w", err)
	}
	if format == "ext4" {
		return src, nil
	}
	dst := filepath.Join(m.cacheDir(), "rootfs-"+sourceKey(source)+".ext4")
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	if err := os.MkdirAll(m.cacheDir(), 0o755); err != nil {
		return "", err
	}
	slog.Info("converting rootfs squashfs → ext4", "source", source)
	if err := m.convertToExt4(ctx, src, dst); err != nil {
		return "", fmt.Errorf("converting rootfs: %w", err)
	}
	return dst, nil
}

// rootfsFormat reports whether path holds a squashfs or an ext2/3/4 image,
// by magic bytes ("hsqs" at offset 0; 0xEF53 at superblock offset 1080).
func rootfsFormat(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, 4)
	if _, err := io.ReadFull(f, buf); err != nil {
		return "", err
	}
	if string(buf) == "hsqs" {
		return "squashfs", nil
	}
	if _, err := f.ReadAt(buf[:2], 1080); err == nil && buf[0] == 0x53 && buf[1] == 0xEF {
		return "ext4", nil
	}
	return "", fmt.Errorf("%s is neither a squashfs nor an ext4 image", path)
}

// convertToExt4 unpacks the squashfs at squashPath and builds an ext4 base
// image at dst with mkfs.ext4 -d (no loop mount required). The image is
// sized from the unpacked contents plus headroom, floored at rootfsSizeMiB.
func (m *Manager) convertToExt4(ctx context.Context, squashPath, dst string) error {
	unpacked, err := os.MkdirTemp(filepath.Dir(dst), "unsquash-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(unpacked)

	// unsquashfs refuses to extract into an existing dir; give it a subdir.
	root := filepath.Join(unpacked, "root")
	if err := run(ctx, "unsquashfs", "-quiet", "-d", root, squashPath); err != nil {
		return err
	}

	used, err := treeSizeMiB(root)
	if err != nil {
		return err
	}
	sizeMiB := int64(rootfsSizeMiB)
	if grown := used + used/4 + 256; grown > sizeMiB {
		sizeMiB = grown
	}

	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := f.Truncate(sizeMiB << 20); err != nil {
		f.Close()
		return err
	}
	f.Close()
	if err := run(ctx, "mkfs.ext4", "-q", "-F", "-d", root, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// treeSizeMiB sums the regular-file sizes under root, in MiB.
func treeSizeMiB(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	return total >> 20, err
}

// Clone produces a writable per-instance rootfs at dst from the base image
// at src, copy-on-write when the filesystem supports reflinks.
func (m *Manager) Clone(ctx context.Context, src, dst string) error {
	return run(ctx, "cp", "--reflink=auto", src, dst)
}

// SizeMiB is the size of a base rootfs image — the floor for an instance's
// disk_mib, since the rootfs can be grown but not shrunk.
func SizeMiB(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size() >> 20, nil
}

// RootfsFloorMiB returns the minimum disk size for a rootfs source when it
// is knowable without resolving: an uploaded ext4 blob is used as-is, and a
// source fetched or converted before has its ext4 in the cache. ok=false
// when only fetching/converting would reveal it — provision's post-resolve
// check covers those. Stats and magic bytes only, so it is safe on the
// request path without resolveMu (cache files appear atomically by rename).
func (m *Manager) RootfsFloorMiB(source string) (int64, bool) {
	if ValidDigest(source) {
		blob := m.blobPath(source)
		if format, err := rootfsFormat(blob); err == nil && format == "ext4" {
			if mib, err := SizeMiB(blob); err == nil {
				return mib, true
			}
		}
	}
	cached := filepath.Join(m.cacheDir(), "rootfs-"+sourceKey(source)+".ext4")
	if mib, err := SizeMiB(cached); err == nil {
		return mib, true
	}
	return 0, false
}

// Resize grows an instance's rootfs clone to sizeMiB before boot: sparse
// truncate (the new space costs nothing until written), then offline
// resize2fs so the filesystem spans the new size. No-op if the clone is
// already that size; shrinking is rejected upstream by validation.
func (m *Manager) Resize(ctx context.Context, rootfsPath string, sizeMiB int64) error {
	info, err := os.Stat(rootfsPath)
	if err != nil {
		return err
	}
	target := sizeMiB << 20
	if target <= info.Size() {
		return nil
	}
	if err := os.Truncate(rootfsPath, target); err != nil {
		return fmt.Errorf("growing rootfs file: %w", err)
	}
	// resize2fs requires a clean filesystem check first; e2fsck exits 1
	// when it corrected something, which is still success for us.
	if err := run(ctx, "e2fsck", "-fp", rootfsPath); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() > 1 {
			return fmt.Errorf("checking rootfs before resize: %w", err)
		}
	}
	if err := run(ctx, "resize2fs", rootfsPath); err != nil {
		return fmt.Errorf("resizing rootfs filesystem: %w", err)
	}
	return nil
}

// InjectConfig loop-mounts the instance's rootfs clone and writes its
// per-instance config: the caller's SSH key and the hostname. The stock
// image has no metadata-reading init, so this (plus ip= boot args) is how
// per-instance config gets in.
func (m *Manager) InjectConfig(ctx context.Context, rootfsPath, hostname, authorizedKey string) (err error) {
	mnt, err := os.MkdirTemp(filepath.Dir(rootfsPath), "mnt-*")
	if err != nil {
		return err
	}
	defer os.Remove(mnt)

	if err := run(ctx, "mount", "-o", "loop", rootfsPath, mnt); err != nil {
		return err
	}
	defer func() {
		if umountErr := run(context.WithoutCancel(ctx), "umount", mnt); umountErr != nil && err == nil {
			err = umountErr
		}
	}()

	sshDir := filepath.Join(mnt, "root", ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(sshDir, "authorized_keys"), []byte(authorizedKey+"\n"), 0o600); err != nil {
		return err
	}

	// The ip= boot config carries no DNS and the stock image ships an empty
	// resolv.conf, so guests get public resolvers. Remove first in case the
	// image makes it a symlink into /run (systemd-resolved convention).
	resolv := filepath.Join(mnt, "etc", "resolv.conf")
	os.Remove(resolv)
	if err := os.WriteFile(resolv, []byte("nameserver 1.1.1.1\nnameserver 8.8.8.8\n"), 0o644); err != nil {
		return err
	}

	return os.WriteFile(filepath.Join(mnt, "etc", "hostname"), []byte(hostname+"\n"), 0o644)
}

func download(ctx context.Context, url, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}

	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %v: %w: %s", name, args, err, out)
	}
	return nil
}
