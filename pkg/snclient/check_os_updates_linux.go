package snclient

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/consol-monitoring/snclient/pkg/utils"
)

var (
	reAPTSecurity = regexp.MustCompile(`(Debian-Security:|Ubuntu:[^/]*/[^-]*-security)`)
	reAPTEntry    = regexp.MustCompile(`^Inst\s+(\S+)\s+\[([^\[]+)\]\s+\((\S+)\s+(.*)\s+\[(\S+)\]\)`)
	reYUMEntry    = regexp.MustCompile(`^(\S+)\.(\S+)\s+(\S+)\s+(\S+)`)

	// system wide locations of the package manager metadata, overridden in tests
	aptSystemListsDir  = "/var/lib/apt/lists"
	yumSystemCacheDirs = []string{"/var/cache/dnf", "/var/cache/yum"}
)

func (l *CheckOSUpdates) addOSBackends(ctx context.Context, check *CheckData) (int, error) {
	addedCount := 0
	var err error
	err = nil

	aptAdded, aptErr := l.addAPT(ctx, check)
	if aptAdded {
		addedCount++
	}
	if aptErr != nil {
		err = fmt.Errorf("error when adding apt: %w", aptErr)
	}

	yumAdded, yumErr := l.addYUM(ctx, check)
	if yumAdded {
		addedCount++
	}
	if yumErr != nil {
		if err == nil {
			err = fmt.Errorf("error when adding yum: %w", yumErr)
		} else {
			err = fmt.Errorf("%w | error when adding yum: %w", err, yumErr)
		}
	}

	return addedCount, err
}

// get packages from apt
func (l *CheckOSUpdates) addAPT(ctx context.Context, check *CheckData) (bool, error) {
	switch l.system {
	case "auto":
		if runtime.GOOS != "linux" {
			return false, nil
		}
		_, err := os.Stat("/usr/bin/apt-get")
		if os.IsNotExist(err) {
			return false, nil
		}
	case "apt":
	default:
		return false, nil
	}

	aptOpts := " -o 'Debug::NoLocking=true'"
	listsDir := aptSystemListsDir
	if l.update {
		cacheDir, err := l.pkgListsDir("apt", []string{"partial"})
		if err != nil {
			return true, err
		}

		if cacheDir != "" {
			aptOpts += fmt.Sprintf(" -o Dir::State::Lists=%q", cacheDir)
			listsDir = cacheDir
		}

		updateOpts := aptOpts + " -o 'APT::Update::Error-Mode=any'"
		output, stderr, rc, err := l.snc.execCommand(ctx, "apt-get update"+updateOpts, l.snc.getBuiltinCmdTimeout())
		if err != nil {
			return true, fmt.Errorf("apt-get update failed: %s\n%s", err.Error(), stderr)
		}
		if rc != 0 {
			return true, fmt.Errorf("apt-get update failed: %s\n%s", output, stderr)
		}
	}

	if err := l.checkMetadataAge(listsDir); err != nil {
		return true, err
	}

	output, stderr, rc, err := l.snc.execCommand(ctx, "apt-get upgrade"+aptOpts+" -s -qq", l.snc.getBuiltinCmdTimeout())
	if err != nil {
		return true, fmt.Errorf("apt-get upgrade failed: %s\n%s", err.Error(), stderr)
	}
	if rc != 0 {
		return true, fmt.Errorf("apt-get upgrade failed: %s\n%s", output, stderr)
	}

	l.parseAPT(output, check)

	return true, nil
}

// pkgListsDir returns the private cache folder path for package manager metadata.
// If the folder does not exist, create it.
// Check its permissions and owner, and make sure that it is not a symlink.
// If no cache folder is required, return an empty string.
func (l *CheckOSUpdates) pkgListsDir(subRoot string, subFolder []string) (string, error) {
	// root does not require cache folder
	if os.Geteuid() == 0 {
		return "", nil
	}
	cacheDir := l.snc.getCacheFolder()
	if err := os.MkdirAll(cacheDir, DefaultCacheFolderPermissions); err != nil {
		return "", fmt.Errorf("failed to create cache directory %s: %w", cacheDir, err)
	}
	dir := cacheDir

	components := append([]string{subRoot}, subFolder...)
	for _, component := range components {
		dir = filepath.Join(dir, component)
		if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
			return "", fmt.Errorf("failed to create pkg cache directory %s: %w", dir, err)
		}

		info, err := os.Lstat(dir)
		if err != nil {
			return "", fmt.Errorf("failed to inspect pkg cache directory %s: %w", dir, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("pkg cache path %s is not a directory", dir)
		}
		if err := l.snc.checkFileOwner(dir); err != nil {
			return "", fmt.Errorf("invalid pkg cache directory: %w", err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", fmt.Errorf("failed to secure pkg cache directory %s: %w", dir, err)
		}
	}

	return filepath.Join(cacheDir, subRoot), nil
}

func (l *CheckOSUpdates) parseAPT(output string, check *CheckData) {
	for line := range strings.SplitSeq(output, "\n") {
		matches := reAPTEntry.FindStringSubmatch(line)
		security := "0"
		if reAPTSecurity.MatchString(line) {
			security = "1"
		}
		if len(matches) < 5 {
			continue
		}
		check.listData = append(check.listData, map[string]string{
			"security":    security,
			"package":     matches[1],
			"version":     matches[3],
			"old_version": matches[2],
			"repository":  matches[4],
			"arch":        matches[5],
		})
	}
}

// get packages from yum
func (l *CheckOSUpdates) addYUM(ctx context.Context, check *CheckData) (bool, error) {
	switch l.system {
	case "auto":
		if runtime.GOOS != "linux" {
			return false, nil
		}
		_, err := os.Stat("/usr/bin/yum")
		if os.IsNotExist(err) {
			return false, nil
		}
	case "yum":
	default:
		return false, nil
	}

	// normally answer from cache only
	yumOpts := " --cacheonly"
	cacheDir := ""

	if l.update {
		var err error
		cacheDir, err = l.pkgListsDir("dnf", nil)
		if err != nil {
			return true, err
		}

		if cacheDir != "" {
			yumOpts = fmt.Sprintf(" --setopt=cachedir=%q", cacheDir)
		}

		// Expiring the private cache before the query forces a metadata refresh
		// and works with both legacy Yum 3 and DNF.
		output, stderr, exitCode, cacheErr := l.snc.execCommand(ctx, "yum"+yumOpts+" clean expire-cache -q", l.snc.getBuiltinCmdTimeout())
		if cacheErr != nil {
			return true, fmt.Errorf("yum cache expiration failed: %s\n%s", cacheErr.Error(), stderr)
		}
		if exitCode != 0 {
			return true, fmt.Errorf("yum cache expiration failed: %s\n%s", output, stderr)
		}
	}

	if err := l.checkMetadataAge(l.yumCacheDir(cacheDir)); err != nil {
		return true, err
	}

	skipUnavailable := "False"
	if l.skipUnavailable {
		skipUnavailable = "True"
	}
	yumOpts += fmt.Sprintf(" --setopt='*.skip_if_unavailable=%s'", skipUnavailable)
	for _, repoID := range l.excludeRepo {
		// exclude the repository for this check only; it is not loaded at all
		yumOpts += fmt.Sprintf(" --setopt=%q", repoID+".enabled=0")
	}

	output, stderr, exitCode, err := l.snc.execCommand(ctx, "yum"+yumOpts+" check-update --security -q", l.snc.getBuiltinCmdTimeout())
	if err != nil {
		return true, fmt.Errorf("yum check-update failed: %s\n%s", err.Error(), stderr)
	}
	if exitCode != 0 && exitCode != 100 {
		return true, fmt.Errorf("yum check-update failed: %s\n%s", output, stderr)
	}
	packageLookup := l.parseYUM(output, "1", check, nil)

	output, stderr, exitCode, err = l.snc.execCommand(ctx, "yum"+yumOpts+" check-update -q", l.snc.getBuiltinCmdTimeout())
	if err != nil {
		return true, fmt.Errorf("yum check-update failed: %s\n%s", err.Error(), stderr)
	}
	if exitCode != 0 && exitCode != 100 {
		return true, fmt.Errorf("yum check-update failed: %s\n%s", output, stderr)
	}
	l.parseYUM(output, "0", check, packageLookup)

	return true, nil
}

func (l *CheckOSUpdates) parseYUM(output, security string, check *CheckData, skipPackages map[string]bool) map[string]bool {
	packages := map[string]bool{}
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, "Obsoleting Packages") {
			break
		}
		matches := reYUMEntry.FindStringSubmatch(line)
		if len(matches) < 3 {
			continue
		}
		if skipPackages[matches[1]] {
			continue
		}
		packages[matches[1]] = true
		check.listData = append(check.listData, map[string]string{
			"security":    security,
			"package":     matches[1],
			"version":     matches[2],
			"old_version": "",
			"repository":  matches[3],
			"arch":        matches[2],
		})
	}

	return packages
}

// yumCacheDir returns the cache directory to inspect for the metadata age
// check. It prefers the private cache directory (used with --update as
// non-root) and otherwise falls back to the first existing system-wide
// yum/dnf cache directory.
func (l *CheckOSUpdates) yumCacheDir(privateCacheDir string) string {
	if privateCacheDir != "" {
		return privateCacheDir
	}

	for _, dir := range yumSystemCacheDirs {
		if _, err := os.Stat(dir); err == nil {
			return dir
		}
	}

	return yumSystemCacheDirs[0]
}

// checkMetadataAge fails with an error if the --max-metadata-age threshold is
// set and the repository metadata found in dir is older than that threshold.
func (l *CheckOSUpdates) checkMetadataAge(dir string) error {
	if l.maxMetadataAge == "" {
		return nil
	}

	maxAgeSec, err := utils.ExpandDuration(l.maxMetadataAge)
	if err != nil {
		return fmt.Errorf("could not parse max-metadata-age: %s", err.Error())
	}
	maxAge := time.Duration(maxAgeSec) * time.Second
	if maxAge <= 0 {
		return nil
	}

	newest, err := newestMTime(dir)
	if err != nil {
		return fmt.Errorf("could not determine repository metadata age in %s: %w", dir, err)
	}

	age := time.Since(newest)
	log.Debugf("repository metadata in %s is %s old (max age: %s)", dir, age.Round(time.Second), maxAge.Round(time.Second))
	if age > maxAge {
		return fmt.Errorf("repository metadata in %s is %s old and exceeds max age of %s", dir, age.Round(time.Second), maxAge.Round(time.Second))
	}

	return nil
}

// newestMTime returns the most recent modification time of any regular file
// found in dir (recursively), skipping lock files and partial download folders.
func newestMTime(dir string) (time.Time, error) {
	var newest time.Time
	found := false
	var accessErrs []error

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			// Permission and similar errors do not stop the walk: other files may
			// still be readable and newer than the threshold.
			if errors.Is(err, fs.ErrPermission) {
				accessErrs = append(accessErrs, err)

				return filepath.SkipDir
			}

			return err
		}
		if entry.IsDir() {
			if entry.Name() == "partial" {
				return filepath.SkipDir
			}

			return nil
		}
		if strings.HasSuffix(entry.Name(), ".lock") || strings.HasSuffix(entry.Name(), "lock") {
			return nil
		}

		info, err := entry.Info()
		if err != nil {
			accessErrs = append(accessErrs, fmt.Errorf("failed to retrieve file info for %s: %w", path, err))

			return nil
		}
		if !found || info.ModTime().After(newest) {
			newest = info.ModTime()
			found = true
		}

		return nil
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("dir walk failed for %s: %w", dir, err)
	}
	if !found {
		if len(accessErrs) > 0 {
			return time.Time{}, fmt.Errorf("no metadata files found (%s)", errors.Join(accessErrs...).Error())
		}

		return time.Time{}, fmt.Errorf("no metadata files found")
	}

	return newest, nil
}
