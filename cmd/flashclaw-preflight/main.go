// Command flashclaw-preflight validates the candidate's configuration before a
// package manager unpacks it. Never start an assistant or contact OpenViking.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"flashclaw/internal/config"
)

func configPath(procRoot, pid string) (string, error) {
	if pid == "0" {
		return filepath.Join(config.DefaultDataDir, config.DefaultPath), nil
	}
	n, err := strconv.ParseUint(pid, 10, 31)
	if err != nil || n == 0 {
		return "", errors.New("cannot identify running flashclaw.service")
	}
	proc := filepath.Join(procRoot, strconv.FormatUint(n, 10))
	b, err := os.ReadFile(filepath.Join(proc, "cmdline"))
	if err != nil {
		return "", errors.New("cannot read running service arguments")
	}
	argv := bytes.Split(bytes.TrimRight(b, "\x00"), []byte{0})
	if len(argv) == 0 || filepath.Base(string(argv[0])) != "flashclaw" {
		return "", errors.New("unrecognized service command; refusing to replace this installation")
	}
	args := make([]string, 0, len(argv)-1)
	for _, v := range argv[1:] {
		args = append(args, string(v))
	}
	flags := flag.NewFlagSet("running service", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("data-dir", config.DefaultDataDir, "")
	flags.String("workspace", ".", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *dir == "" {
		return "", errors.New("unrecognized running service flags")
	}
	if !filepath.IsAbs(*dir) {
		cwd, err := os.Readlink(filepath.Join(proc, "cwd"))
		if err != nil {
			return "", err
		}
		*dir = filepath.Join(cwd, *dir)
	}
	return filepath.Join(*dir, config.DefaultPath), nil
}
func check(procRoot, pid string) error {
	path, err := configPath(procRoot, pid)
	if err != nil {
		return err
	}
	_, err = config.Load(path)
	return err
}
func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "expected service MainPID (0 when stopped)")
		os.Exit(2)
	}
	if err := check("/proc", os.Args[1]); err != nil {
		fmt.Fprintf(os.Stderr, "FlashClaw upgrade refused before replacing the installed version: %v\n", err)
		os.Exit(1)
	}
}
