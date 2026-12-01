package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func IsExecutableFile(path string) bool {
	stat, err := os.Stat(path)
	if err != nil || stat.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return stat.Mode().Perm()&0111 != 0
}

// BinarySearchDirectories is swapped in tests so real local agy installations are never probed.
var BinarySearchDirectories = GetBinarySearchDirectories

func GetBinarySearchDirectories() []string {
	var dirs []string
	home, _ := os.UserHomeDir()

	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "bin"),
			filepath.Join(home, ".gemini", "antigravity-cli"),
			filepath.Join(home, ".gemini", "antigravity-cli", "bin"),
			filepath.Join(home, ".gemini", "bin"),
			filepath.Join(home, ".antigravity", "bin"),
			filepath.Join(home, ".antigravity"),
			filepath.Join(home, "Applications", "Antigravity.app", "Contents", "MacOS"),
			filepath.Join(home, "Library", "Application Support", "Antigravity", "bin"),
			filepath.Join(home, "Library", "Application Support", "antigravity-cli"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".yarn", "bin"),
			filepath.Join(home, ".nix-profile", "bin"),
			filepath.Join(home, "go", "bin"),
		)
		if runtime.GOOS == "windows" {
			dirs = append(dirs,
				filepath.Join(home, "AppData", "Local", "Programs", "Antigravity"),
				filepath.Join(home, "AppData", "Local", "Programs", "antigravity-cli"),
				filepath.Join(home, "AppData", "Local", "Microsoft", "WinGet", "Links"),
				filepath.Join(home, "scoop", "shims"),
			)
		}
	}

	// Standard system paths across macOS, Linux, and Unix
	dirs = append(dirs,
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/local/sbin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
		"/opt/local/bin",
		"/opt/local/sbin",
		"/nix/var/nix/profiles/default/bin",
		"/var/lib/snapd/snap/bin",
		"/snap/bin",
		"/Applications/Antigravity.app/Contents/MacOS",
	)

	// Windows system paths
	if runtime.GOOS == "windows" {
		if pf := os.Getenv("ProgramFiles"); pf != "" {
			dirs = append(dirs, filepath.Join(pf, "Antigravity"), filepath.Join(pf, "antigravity-cli"))
		}
		if pfx86 := os.Getenv("ProgramFiles(x86)"); pfx86 != "" {
			dirs = append(dirs, filepath.Join(pfx86, "Antigravity"), filepath.Join(pfx86, "antigravity-cli"))
		}
		if pd := os.Getenv("ProgramData"); pd != "" {
			dirs = append(dirs, filepath.Join(pd, "chocolatey", "bin"))
		}
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			dirs = append(dirs,
				filepath.Join(la, "Programs", "Antigravity"),
				filepath.Join(la, "Microsoft", "WinGet", "Links"),
			)
		}
	}

	return dirs
}

func ResolveBinaryPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		trimmed = "agy"
	}
	expanded := ExpandHome(trimmed)

	// If explicit path with directory separators was provided:
	if strings.ContainsAny(expanded, "/\\") {
		if IsExecutableFile(expanded) {
			return expanded
		}
		if lp, err := exec.LookPath(expanded); err == nil {
			return lp
		}
		return expanded
	}

	// Try in current process PATH first
	if lp, err := exec.LookPath(expanded); err == nil {
		return lp
	}

	// Not in PATH, search comprehensive candidate locations
	baseNames := []string{expanded}
	if expanded == "agy" {
		baseNames = append(baseNames, "antigravity")
	} else if expanded == "antigravity" {
		baseNames = append(baseNames, "agy")
	}

	if runtime.GOOS == "windows" {
		var winNames []string
		for _, name := range baseNames {
			winNames = append(winNames, name)
			if !strings.HasSuffix(strings.ToLower(name), ".exe") {
				winNames = append(winNames, name+".exe", name+".cmd", name+".bat")
			}
		}
		baseNames = winNames
	}

	for _, dir := range BinarySearchDirectories() {
		for _, name := range baseNames {
			target := filepath.Join(dir, name)
			if IsExecutableFile(target) {
				return target
			}
		}
	}

	return expanded
}

func ValidateBinaryPath(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return fmt.Errorf("binary_path cannot be empty")
	}
	if strings.ContainsAny(trimmed, ";|&$`\n\r<>") {
		return fmt.Errorf("security violation: binary_path contains illegal shell metacharacters: %q", path)
	}

	expanded := ExpandHome(trimmed)
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(expanded, "\\", "/")))
	base = strings.TrimSuffix(base, ".exe")
	base = strings.TrimSuffix(base, ".cmd")
	base = strings.TrimSuffix(base, ".bat")
	if base != "agy" && base != "antigravity" {
		return fmt.Errorf("security policy violation: binary_path must be an 'agy' or 'antigravity' executable, got %q", filepath.Base(trimmed))
	}
	return nil
}

func ValidateWorkdir(dir string) (string, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return "", nil
	}
	expanded := ExpandHome(trimmed)
	clean := filepath.Clean(expanded)
	abs, err := filepath.Abs(clean)
	if err != nil {
		return "", fmt.Errorf("invalid workdir path: %w", err)
	}
	if stat, err := os.Stat(abs); err == nil {
		if !stat.IsDir() {
			return "", fmt.Errorf("workdir is not a directory: %s", abs)
		}
	}
	return abs, nil
}

func ExpandHome(path string) string {
	trimmed := strings.TrimSpace(path)
	if strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, "~\\") || trimmed == "~" {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			if trimmed == "~" {
				return home
			}
			return filepath.Join(home, trimmed[2:])
		}
	}
	return trimmed
}
