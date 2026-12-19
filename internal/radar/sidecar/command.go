package sidecar

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	ErrBundle         = errors.New("bundled Radar sidecar is unavailable or invalid")
	ErrNodeNotOnPATH  = errors.New("Node.js was not found on PATH")
	ErrNodeExecutable = errors.New("Radar Node executable is unavailable or invalid")
	ErrEntrypoint     = errors.New("compiled Radar sidecar entrypoint is unavailable or invalid")
)

// Command contains validated executable and entrypoint paths.
type Command struct {
	executable, entry string
	args              []string
	knowledge         bool
}

// Development uses a trusted Node install and a compiled JavaScript entrypoint.
// When node is empty it resolves Node from the developer's PATH.
func Development(node, entry string) (Command, error) {
	if node == "" {
		var err error
		node, err = exec.LookPath("node")
		if err != nil {
			return Command{}, fmt.Errorf("%w: %w", ErrNodeNotOnPATH, err)
		}
	} else if !filepath.IsAbs(node) {
		return Command{}, errors.New("the development Node path must be absolute")
	}
	return resolve(node, entry)
}

// Bundled resolves <install>/radar/node[.exe] and <install>/radar/dist/index.js.
// bobaExecutable should be the path returned by os.Executable.
func Bundled(bobaExecutable string) (Command, error) {
	if !filepath.IsAbs(bobaExecutable) {
		return Command{}, fmt.Errorf("%w: Boba executable path must be absolute", ErrBundle)
	}
	path, err := filepath.EvalSymlinks(bobaExecutable)
	if err != nil {
		return Command{}, fmt.Errorf("%w: %w", ErrBundle, err)
	}
	root := filepath.Join(filepath.Dir(path), "radar")
	node := "node"
	if runtime.GOOS == "windows" {
		node += ".exe"
	}
	cmd, err := resolve(filepath.Join(root, node), filepath.Join(root, "dist", "index.js"))
	if err != nil {
		return Command{}, fmt.Errorf("%w: %w", ErrBundle, err)
	}
	for _, path := range []string{cmd.executable, cmd.entry} {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return Command{}, fmt.Errorf("%w: bundle path escapes the installation", ErrBundle)
		}
	}
	return cmd, nil
}

func resolve(node, entry string) (Command, error) {
	executable, info, err := regular(node)
	if err != nil {
		return Command{}, fmt.Errorf("%w: %w", ErrNodeExecutable, err)
	}
	if (runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(executable), ".exe")) ||
		(runtime.GOOS != "windows" && info.Mode().Perm()&0111 == 0) {
		return Command{}, ErrNodeExecutable
	}
	script, _, err := regular(entry)
	if err != nil {
		return Command{}, fmt.Errorf("%w: %w", ErrEntrypoint, err)
	}
	if filepath.Ext(script) != ".js" {
		return Command{}, ErrEntrypoint
	}
	return Command{executable: executable, entry: script, args: []string{script}}, nil
}

func regular(path string) (string, os.FileInfo, error) {
	if path == "" {
		return "", nil, ErrStartup
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", nil, err
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, ErrStartup
	}
	return canonical, info, nil
}

func childEnvironment() []string {
	env := []string{}
	if runtime.GOOS == "windows" {
		for _, key := range []string{"SystemRoot", "WINDIR"} {
			if value, ok := os.LookupEnv(key); ok {
				env = append(env, key+"="+value)
			}
		}
	}
	return env
}
