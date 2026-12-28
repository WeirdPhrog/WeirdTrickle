package iptables

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

type commandFailure struct {
	command string
	err     error
	stderr  string
}

func (e *commandFailure) Error() string {
	return fmt.Sprintf("%s failed: %v: %s", e.command, e.err, e.stderr)
}
func (e *commandFailure) Unwrap() error { return e.err }

func (e *commandFailure) forbidden() bool {
	message := strings.ToLower(e.stderr)
	return strings.Contains(message, "permission denied") || strings.Contains(message, "operation not permitted")
}

// mayBeConflict reports whether a failed command could succeed after reading
// the tables again.
func mayBeConflict(err error) bool {
	var failure *commandFailure
	return errors.As(err, &failure) && !failure.forbidden() && !failure.cannotOpenTable() &&
		!errors.Is(err, exec.ErrNotFound)
}

func isLockFailure(err error) bool {
	var failure *commandFailure
	if !errors.As(err, &failure) || failure.forbidden() {
		return false
	}
	message := strings.ToLower(failure.stderr)
	return strings.Contains(message, "xtables lock") || strings.Contains(message, "xtables-lock") || strings.Contains(message, "resource temporarily unavailable")
}

// cannotOpenTable recognizes the utility's own message. It names no cause: the
// table may be missing, or the kernel may be short of memory.
func (e *commandFailure) cannotOpenTable() bool {
	return strings.Contains(e.stderr, "initialize table") || strings.Contains(e.stderr, "_tables_names")
}

type realIPTables struct {
	saveCmd    string
	restoreCmd string
	tablesFile string
	proto      Protocol
}

func NewRealIPTables() *realIPTables {
	return &realIPTables{
		saveCmd:    "iptables-save",
		restoreCmd: "iptables-restore",
		tablesFile: "/proc/net/ip_tables_names",
		proto:      ProtocolIPv4,
	}
}

func NewRealIP6Tables() *realIPTables {
	return &realIPTables{
		saveCmd:    "ip6tables-save",
		restoreCmd: "ip6tables-restore",
		tablesFile: "/proc/net/ip6_tables_names",
		proto:      ProtocolIPv6,
	}
}

func (ipt *realIPTables) Proto() Protocol {
	return ipt.proto
}

func (ipt *realIPTables) Tables() ([]string, error) {
	data, err := os.ReadFile(ipt.tablesFile)
	return strings.Fields(string(data)), err
}

func (ipt *realIPTables) Save() ([]byte, error) {
	cmd := exec.Command(ipt.saveCmd)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, &commandFailure{ipt.saveCmd, err, stderr.String()}
	}

	return stdout.Bytes(), nil
}

func (ipt *realIPTables) Restore(data []byte) error {
	cmd := exec.Command(ipt.restoreCmd, "--noflush")

	var stderr bytes.Buffer
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return &commandFailure{ipt.restoreCmd, err, stderr.String()}
	}

	return nil
}
