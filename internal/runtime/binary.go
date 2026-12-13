package runtime

import (
	"context"
	"debug/elf"
	"errors"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The staged executable is already synced and private, on the same filesystem.
func publishEngineBinary(target, staged string) error {
	if i, err := os.Lstat(target); err == nil && !i.Mode().IsRegular() {
		return errors.New("unsafe managed binary")
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(staged, target); err != nil {
		return err
	}
	return syncEngineDir(filepath.Dir(target))
}

func copyEngineBinary(ctx context.Context, target, source string) error {
	i, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !i.Mode().IsRegular() || i.Size() < 4 || i.Size() > maxBinary {
		return errors.New("unsafe managed binary")
	}
	f, err := os.Open(source)
	if err != nil {
		return err
	}
	defer f.Close()
	return copyOpenEngineBinary(ctx, target, f, i.Size())
}

func copyOpenEngineBinary(ctx context.Context, target string, f *os.File, size int64) error {
	return atomicEngineWrite(target, 0700, func(out *os.File) error {
		n, err := copyEngineStream(ctx, out, io.LimitReader(f, maxBinary+1))
		if err != nil {
			return err
		}
		if n != size {
			return errors.New("managed binary size changed")
		}
		return ctx.Err()
	})
}

func checkBinaryVersion(ctx context.Context, path string, c v1.EngineCommand) error {
	arg := "version"
	if c.Name == "realm" {
		arg = "--version"
	}
	var output commandOutput
	if err := runControlledOutput(ctx, &output, path, arg); err != nil {
		return err
	}
	line, _, _ := strings.Cut(string(output.data), "\n")
	fields := strings.Fields(line)
	switch c.Name {
	case "sing-box":
		if len(fields) == 3 && fields[0] == "sing-box" && fields[1] == "version" && fields[2] == c.Version {
			return nil
		}
	case "xray", "realm":
		if len(fields) >= 2 && strings.EqualFold(fields[0], c.Name) && fields[1] == c.Version {
			return nil
		}
	}
	return errors.New("installed engine version mismatch")
}

// Verify execution before publishing a download or changing live configuration.
func (m *Managed) verifyBinary(ctx context.Context, binary string, c v1.EngineCommand) string {
	if err := checkpoint(ctx, "verify_binary"); err != nil {
		return "engine_io_failed"
	}
	err := m.checkVersion(ctx, binary, c)
	if err == nil {
		return ""
	}
	reportFailure(ctx, err)
	if !errors.Is(err, os.ErrNotExist) {
		return "engine_binary_unusable"
	}
	loader, inspectErr := missingInterpreter(binary, m.hostRoot)
	if inspectErr != nil || loader == "" {
		return "engine_binary_unusable"
	}
	message := "引擎缺少动态加载器"
	switch loader {
	case "/lib/ld-linux-aarch64.so.1", "/lib64/ld-linux-x86-64.so.2",
		"/lib/ld-musl-aarch64.so.1", "/lib/ld-musl-x86_64.so.1":
		message += " " + loader
	}
	reportReason(ctx, message, nil)
	return "engine_dependency_missing"
}

func missingInterpreter(binary, hostRoot string) (string, error) {
	loader, err := elfInterpreter(binary)
	if err != nil || loader == "" {
		return "", err
	}
	_, err = os.Stat(filepath.Join(hostRoot, loader))
	if os.IsNotExist(err) {
		return loader, nil
	}
	return "", err
}

func elfInterpreter(binary string) (string, error) {
	f, err := elf.Open(binary)
	if err != nil {
		return "", err
	}
	defer f.Close()
	for _, p := range f.Progs {
		if p.Type != elf.PT_INTERP {
			continue
		}
		if p.Filesz < 2 || p.Filesz > 4096 {
			return "", errors.New("invalid ELF interpreter")
		}
		b, err := io.ReadAll(io.LimitReader(p.Open(), 4097))
		if err != nil {
			return "", err
		}
		if len(b) != int(p.Filesz) || b[len(b)-1] != 0 {
			return "", errors.New("invalid ELF interpreter")
		}
		loader := string(b[:len(b)-1])
		if !filepath.IsAbs(loader) || filepath.Clean(loader) != loader || strings.ContainsRune(loader, 0) {
			return "", errors.New("invalid ELF interpreter")
		}
		return loader, nil
	}
	return "", nil
}
