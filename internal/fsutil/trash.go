package fsutil

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// renameFile is a package-level indirection over os.Rename to allow testing
// cross-device (EXDEV) fallback behavior deterministically.
var renameFile = os.Rename

// MoveToTrash moves filePath to the user's FreeDesktop.org Trash directory,
// honoring XDG_DATA_HOME with fallback to ~/.local/share.
// It returns the destination path inside Trash/files.
func MoveToTrash(filePath string) (string, error) {
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("fsutil: resolve user home dir: %w", err)
		}
		dataHome = filepath.Join(home, ".local", "share")
	} else if !filepath.IsAbs(dataHome) {
		return "", fmt.Errorf("fsutil: XDG_DATA_HOME must be an absolute path, got %q", dataHome)
	}
	return MoveToTrashInDataHome(filePath, dataHome)
}

// MoveToTrashInDataHome moves filePath into <xdgDataHome>/Trash according to
// the FreeDesktop.org Trash Specification 1.0. It creates <xdgDataHome>/Trash/files
// and <xdgDataHome>/Trash/info (mode 0700), resolves filename collisions atomically
// via O_CREATE|O_EXCL on the .trashinfo file, writes the .trashinfo metadata,
// and moves the file or directory (falling back to recursive copy+remove on EXDEV).
// It returns the destination path inside <xdgDataHome>/Trash/files.
func MoveToTrashInDataHome(filePath, xdgDataHome string) (string, error) {
	if filePath == "" {
		return "", errors.New("fsutil: file path must not be empty")
	}
	if xdgDataHome == "" {
		return "", errors.New("fsutil: xdgDataHome must not be empty")
	}
	if !filepath.IsAbs(xdgDataHome) {
		return "", fmt.Errorf("fsutil: xdgDataHome must be an absolute path, got %q", xdgDataHome)
	}

	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return "", fmt.Errorf("fsutil: resolve absolute path for %q: %w", filePath, err)
	}
	if absPath == "/" || absPath == filepath.VolumeName(absPath)+string(filepath.Separator) {
		return "", errors.New("fsutil: refusing to trash filesystem root")
	}
	if _, err := os.Lstat(absPath); err != nil {
		return "", fmt.Errorf("fsutil: stat %q: %w", absPath, err)
	}

	trashDir := filepath.Join(xdgDataHome, "Trash")
	filesDir := filepath.Join(trashDir, "files")
	infoDir := filepath.Join(trashDir, "info")

	for _, dir := range []string{trashDir, filesDir, infoDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("fsutil: create trash dir %q: %w", dir, err)
		}
	}

	base := filepath.Base(absPath)
	infoFile, infoPath, dstPath, err := reserveTrashEntry(infoDir, filesDir, base)
	if err != nil {
		return "", err
	}

	now := time.Now()
	infoContent := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n",
		escapeTrashPath(absPath),
		now.Format("2006-01-02T15:04:05"),
	)
	if _, err := io.WriteString(infoFile, infoContent); err != nil {
		_ = infoFile.Close()
		_ = os.Remove(infoPath)
		return "", fmt.Errorf("fsutil: write trashinfo %q: %w", infoPath, err)
	}
	if err := infoFile.Sync(); err != nil {
		_ = infoFile.Close()
		_ = os.Remove(infoPath)
		return "", fmt.Errorf("fsutil: sync trashinfo %q: %w", infoPath, err)
	}
	if err := infoFile.Close(); err != nil {
		_ = os.Remove(infoPath)
		return "", fmt.Errorf("fsutil: close trashinfo %q: %w", infoPath, err)
	}

	if err := movePath(absPath, dstPath); err != nil {
		_ = os.Remove(infoPath)
		return "", fmt.Errorf("fsutil: move %q to trash %q: %w", absPath, dstPath, err)
	}

	return dstPath, nil
}

// reserveTrashEntry atomically creates a unique .trashinfo file using
// O_CREATE|O_EXCL and ensures the matching entry in filesDir does not exist.
func reserveTrashEntry(infoDir, filesDir, base string) (*os.File, string, string, error) {
	ext := splitExt(base)
	stem := strings.TrimSuffix(base, ext)

	for i := 1; ; i++ {
		candidate := base
		if i > 1 {
			candidate = fmt.Sprintf("%s.%d%s", stem, i, ext)
		}
		infoPath := filepath.Join(infoDir, candidate+".trashinfo")
		dstPath := filepath.Join(filesDir, candidate)

		f, err := os.OpenFile(infoPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, "", "", fmt.Errorf("fsutil: create trashinfo %q: %w", infoPath, err)
		}

		// Guard against an orphaned entry already present in Trash/files.
		if _, statErr := os.Lstat(dstPath); statErr == nil {
			_ = f.Close()
			_ = os.Remove(infoPath)
			continue
		} else if !errors.Is(statErr, os.ErrNotExist) {
			_ = f.Close()
			_ = os.Remove(infoPath)
			return nil, "", "", fmt.Errorf("fsutil: check trash destination %q: %w", dstPath, statErr)
		}

		return f, infoPath, dstPath, nil
	}
}

// escapeTrashPath URL-escapes each segment of absPath while preserving '/'.
func escapeTrashPath(absPath string) string {
	parts := strings.Split(filepath.ToSlash(absPath), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// movePath moves src to dst using rename, falling back to recursive copy and
// remove when src and dst reside on different filesystems (EXDEV).
func movePath(src, dst string) error {
	err := renameFile(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}

	if err := copyRecursive(src, dst); err != nil {
		_ = os.RemoveAll(dst)
		return err
	}
	if err := os.RemoveAll(src); err != nil {
		_ = os.RemoveAll(dst)
		return err
	}
	return nil
}

// copyRecursive copies a file, symlink, or directory tree from src to dst.
func copyRecursive(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}

	mode := info.Mode()
	switch {
	case mode&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)

	case info.IsDir():
		// Create writable first so children can be copied even if src is read-only.
		if err := os.Mkdir(dst, 0o700); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if err := copyRecursive(filepath.Join(src, name), filepath.Join(dst, name)); err != nil {
				return err
			}
		}
		if err := os.Chmod(dst, mode.Perm()); err != nil {
			return err
		}
		_ = os.Chtimes(dst, info.ModTime(), info.ModTime())
		return nil

	case mode.IsRegular():
		in, err := OpenRegularNoFollow(src)
		if err != nil {
			return err
		}
		defer in.Close()

		out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode.Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		if err := out.Sync(); err != nil {
			_ = out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
		_ = os.Chtimes(dst, info.ModTime(), info.ModTime())
		return nil

	default:
		return fmt.Errorf("fsutil: refusing to copy non-regular file %q (mode %s)", src, mode.Type())
	}
}
