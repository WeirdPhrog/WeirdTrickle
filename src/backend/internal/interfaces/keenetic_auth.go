//go:build entware_kn

package interfaces

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// Never probe the HTTP RCI endpoint to discover whether it needs a token.
// ndmc talks to the firmware locally. Only a recognized pre-5.2 title can
// opt into the legacy behavior. Component versions in the output may differ.
func legacyKeeneticFirmware() (legacy, known bool) {
	ctx, cancel := context.WithTimeout(context.Background(), keeneticRCITimeout)
	defer cancel()
	for _, path := range []string{"/bin/ndmc", "/usr/bin/ndmc", "/sbin/ndmc", "/usr/sbin/ndmc"} {
		out, err := exec.CommandContext(ctx, path, "-c", "show version").Output()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, false
		}
		return legacyKeeneticTitle(string(out))
	}
	return false, false
}

func legacyKeeneticTitle(output string) (legacy, known bool) {
	for line := range strings.SplitSeq(output, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(key) != "title" {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			return false, false
		}
		parts := strings.Split(fields[0], ".")
		if len(parts) < 2 {
			return false, false
		}
		for _, p := range parts {
			if len(p) == 0 || strings.Trim(p, "0123456789") != "" {
				return false, false
			}
		}
		switch parts[0] {
		case "2", "3", "4":
			return true, true
		case "5":
			return parts[1] == "0" || parts[1] == "1" || parts[1] == "00" || parts[1] == "01", true
		}
		return false, true
	}
	return false, false
}

// GetIfaceAliases serializes calls. Cache only a recognized firmware version.
// A failed local probe must never trigger an anonymous HTTP request.
func cachedLegacyFirmware(probe func() (legacy, known bool)) func() bool {
	var legacy, known bool
	var retryAfter time.Time
	return func() bool {
		if !known && !time.Now().Before(retryAfter) {
			legacy, known = probe()
			if !known {
				if retryAfter.IsZero() {
					log.Warn().Msg("cannot determine Keenetic firmware; skipping anonymous RCI and retrying on a later interface listing")
				}
				retryAfter = time.Now().Add(time.Minute)
			}
		}
		return known && legacy
	}
}

// The token is deliberately outside config.yaml, the UI and installer backups.
// Read once per interface listing so rotation takes effect without restarting.
func (a *KeeneticRouterSpecificAPI) rciToken() (string, error) {
	info, err := os.Lstat(a.tokenPath)
	if errors.Is(err, os.ErrNotExist) {
		if a.legacy() {
			return "", nil
		}
		return "", fmt.Errorf("local RCI token not configured")
	}
	const maxSize = 4096
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSize {
		return "", fmt.Errorf("local RCI token must be a private regular file")
	}
	f, err := os.Open(a.tokenPath)
	if err != nil {
		return "", fmt.Errorf("cannot open local RCI token")
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) || (runtime.GOOS == "linux" && current.Mode().Perm()&0077 != 0) {
		return "", fmt.Errorf("local RCI token must be a private regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return "", fmt.Errorf("cannot read local RCI token")
	}
	token := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if token == "" || len(data) > maxSize {
		return "", fmt.Errorf("invalid local RCI token")
	}
	for _, ch := range token {
		if ch < '!' || ch > '~' {
			return "", fmt.Errorf("invalid local RCI token")
		}
	}
	return token, nil
}
