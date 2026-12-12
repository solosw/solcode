package trigger

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func validatePath(name string) error {
	if !filepath.IsLocal(name) || len(name) > 4096 || strings.ContainsAny(name, "\x00\r\n|;&<>$\x60") {
		return fmt.Errorf("check must be a project-relative script path")
	}
	for _, part := range strings.Split(filepath.ToSlash(name), "/") {
		if part == ".." {
			return fmt.Errorf("check cannot traverse parent directories")
		}
	}
	return nil
}

const scriptLimit = 1 << 20

func readScript(dir, name string) ([]byte, string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	// Reject links even inside the root. OpenRoot also enforces containment if
	// a parent directory is replaced between the component checks and open.
	name = filepath.Clean(name)
	for p := name; p != "."; p = filepath.Dir(p) {
		info, err := root.Lstat(p)
		if err != nil {
			return nil, "", err
		}
		if info.Mode()&os.ModeSymlink != 0 || p == name && !info.Mode().IsRegular() {
			return nil, "", fmt.Errorf("check requires a regular file without symlinks")
		}
	}
	file, err := root.OpenFile(name, os.O_RDONLY|scriptOpenFlags, 0)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, "", err
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("check must be a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, scriptLimit+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > scriptLimit || bytes.IndexByte(data, 0) >= 0 {
		return nil, "", fmt.Errorf("check must be a text script up to 1 MiB")
	}
	executable := info.Mode().Perm()&0111 != 0 && bytes.HasPrefix(data, []byte("#!/"))
	if !executable && filepath.Ext(name) != ".sh" {
		return nil, "", fmt.Errorf("check requires an executable script with an absolute shebang or a .sh file")
	}
	return data, fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

type checkOutput struct{ strings.Builder }

func (w *checkOutput) Write(b []byte) (int, error) {
	if len(b)+w.Len() > 16384 {
		return 0, fmt.Errorf("check output exceeds 16384 bytes")
	}
	return w.Builder.Write(b)
}

func runCheck(ctx context.Context, dir, name, digest string) (string, error) {
	data, current, err := readScript(dir, name)
	if err != nil {
		return "", err
	}
	if current != digest {
		return "", fmt.Errorf("check script changed since scheduling")
	}
	// Execute exactly the verified bytes, never reopen the mutable project
	// pathname. A private copy also lets the kernel handle shebang arguments.
	tmp, err := os.MkdirTemp("", "solcode-check-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	path := filepath.Join(tmp, "check")
	if err := os.WriteFile(path, data, 0700); err != nil {
		return "", err
	}
	var cmd *exec.Cmd
	if bytes.HasPrefix(data, []byte("#!/")) {
		cmd = exec.CommandContext(ctx, path)
	} else {
		cmd = exec.CommandContext(ctx, "/bin/sh", path)
	}
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin", "LANG=C"}
	cmd.WaitDelay = time.Second
	configureCheck(cmd)
	var out checkOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}
