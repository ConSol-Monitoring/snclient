package snclient

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckAPTUpdates(t *testing.T) {
	snc := StartTestAgent(t, "")

	// mock apt-get command from output of: apt-get upgrade
	tmpPath := MockSystemUtilities(t, map[string]string{
		"apt-get": `
NOTE: This is only a simulation!
      apt-get needs root privileges for real execution.
      Keep also in mind that locking is deactivated,
      so don't depend on the relevance to the real current situation!
Inst base-files [12.4+deb12u4] (12.4+deb12u5 Debian:12.5/stable [amd64])
Conf base-files (12.4+deb12u5 Debian:12.5/stable [amd64])
Inst tar [1.34+dfsg-1.2] (1.34+dfsg-1.2+deb12u1 Debian:12.5/stable [amd64])
Conf tar (1.34+dfsg-1.2+deb12u1 Debian:12.5/stable [amd64])`,
	})
	defer os.RemoveAll(tmpPath)
	res := snc.RunCheck("check_os_updates", []string{"--system=apt", "-m", "-1"})
	assert.Equalf(t, CheckExitWarning, res.State, "state Warning")
	assert.Containsf(t, string(res.BuildPluginOutput()), "WARNING - 0 security updates / 2 updates available. |'security'=0;;0;0 'updates'=2;0;;0", "output matches")

	// mock apt-get command from output of: apt-get upgrade
	tmpPath = MockSystemUtilities(t, map[string]string{
		"apt-get": `
NOTE: This is only a simulation!
      apt-get needs root privileges for real execution.
      Keep also in mind that locking is deactivated,
      so don't depend on the relevance to the real current situation!
Inst base-files [12.4+deb12u4] (12.4+deb12u5 Debian:12.5/stable [amd64])
Conf base-files (12.4+deb12u5 Debian:12.5/stable [amd64])
Inst tar [1.34+dfsg-1.2] (1.34+dfsg-1.2+deb12u1 Debian:12.5/stable [amd64])
Conf tar (1.34+dfsg-1.2+deb12u1 Debian:12.5/stable [amd64])
Inst runc [1.1.5+ds1-1+b1] (1.1.5+ds1-1+deb12u1 Debian:12.5/stable, Debian-Security:12/stable-security [amd64])
Inst steam-libs-i386:i386 [1:1.0.0.78] (1:1.0.0.79 Steam launcher:repo.steampowered.com [i386])`,
	})
	defer os.RemoveAll(tmpPath)
	res = snc.RunCheck("check_os_updates", []string{"--system=apt", "-m", "-1"})
	assert.Equalf(t, CheckExitCritical, res.State, "state Critical")
	assert.Containsf(t, string(res.BuildPluginOutput()), "CRITICAL - 1 security updates / 3 updates available. |'security'=1;;0;0 'updates'=3;0;;0", "output matches")

	StopTestAgent(t, snc)
}

func TestCheckAPTUpdatesWithPrivateLists(t *testing.T) {
	snc := StartTestAgent(t, "")
	defer StopTestAgent(t, snc)
	cacheRoot := filepath.Join(t.TempDir(), "cache root's")
	t.Setenv("CACHE_DIRECTORY", cacheRoot)
	argsFile := mockAPTUtility(t, `Inst base-files [12.4+deb12u4] (12.4+deb12u5 Debian:12.5/stable [amd64])`)

	res := snc.RunCheck("check_os_updates", []string{"--system=apt", "--update", "-m", "-1"})
	assert.Equal(t, CheckExitWarning, res.State)
	assert.Contains(t, string(res.BuildPluginOutput()), "0 security updates / 1 updates available")

	argsRaw, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	args := strings.Split(strings.TrimSpace(string(argsRaw)), "\n")
	require.Len(t, args, 2)

	if os.Geteuid() != 0 {
		listsDir := filepath.Join(cacheRoot, "apt")
		assert.Contains(t, args[0], "<update>")
		assert.Contains(t, args[0], "<Dir::State::Lists="+listsDir+">")
		assert.Contains(t, args[0], "<APT::Update::Error-Mode=any>")
		assert.Contains(t, args[1], "<upgrade>")
		assert.Contains(t, args[1], "<Dir::State::Lists="+listsDir+">")
		assert.NotContains(t, args[1], "<APT::Update::Error-Mode=any>")
		for _, dir := range []string{filepath.Join(cacheRoot, "apt"), listsDir, filepath.Join(listsDir, "partial")} {
			info, err := os.Stat(dir)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		}
	}
}

func TestCheckAPTRejectsSymlinkedCache(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skipf("test does not work with when started as root (private cache will not be used)")
	}
	snc := StartTestAgent(t, "")
	defer StopTestAgent(t, snc)
	mockAPTUtility(t, "")
	cacheRoot := t.TempDir()
	t.Setenv("CACHE_DIRECTORY", cacheRoot)
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(cacheRoot, "apt")))

	res := snc.RunCheck("check_os_updates", []string{"--system=apt", "--update"})
	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Contains(t, string(res.BuildPluginOutput()), "pkg cache path")
	assert.Contains(t, string(res.BuildPluginOutput()), "is not a directory")
}

func TestCheckYUMUpdates(t *testing.T) {
	snc := StartTestAgent(t, "")

	// Mock yum command from output of: yum check-update -q
	yumOutput := `
bind-export-libs.x86_64    32:9.11.4-26.P2.el7_9.15       updates
ca-certificates.noarch     2023.2.60_v7.0.306-72.el7_9    updates
cronie.x86_64              1.4.11-25.el7_9                updates
Obsoleting Packages
grub2-tools.x86_64         1:2.06-70.el9_3.2.rocky.0.2    baseos
    grub2-tools.x86_64     1:2.06-46.el9.rocky.0.1        @baseos`
	argsFile := mockYUMUtility(t, yumOutput, "", 100)
	cacheRoot := filepath.Join(t.TempDir(), "cache root's")
	t.Setenv("CACHE_DIRECTORY", cacheRoot)

	res := snc.RunCheck("check_os_updates", []string{"--system=yum", "-m", "-1"})
	assert.Equalf(t, CheckExitCritical, res.State, "state Critical")
	assert.Containsf(t, string(res.BuildPluginOutput()), "CRITICAL - 3 security updates / 0 updates available. |'security'=3;;0;0 'updates'=0;0;;0", "output matches")

	argsRaw, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	args := strings.Split(strings.TrimSpace(string(argsRaw)), "\n")
	require.Len(t, args, 2)

	StopTestAgent(t, snc)
}

func TestCheckYUMUnavailableRepositoriesFail(t *testing.T) {
	snc := StartTestAgent(t, "")
	mockYUMUtility(t, "", "Failed to download metadata for repo 'baseos'", 1)
	t.Setenv("CACHE_DIRECTORY", t.TempDir())

	res := snc.RunCheck("check_os_updates", []string{"--system=yum", "-m", "-1"})
	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Contains(t, string(res.BuildPluginOutput()), "yum check-update failed")
	assert.Contains(t, string(res.BuildPluginOutput()), "Failed to download metadata for repo 'baseos'")

	StopTestAgent(t, snc)
}

func TestCheckYUMSkipUnavailableFlag(t *testing.T) {
	snc := StartTestAgent(t, "")
	yumOutput := `cronie.x86_64              1.4.11-25.el7_9                updates`

	run := func(args []string, want string) {
		argsFile := mockYUMUtility(t, yumOutput, "", 100)
		t.Setenv("CACHE_DIRECTORY", t.TempDir())
		res := snc.RunCheck("check_os_updates", append([]string{"--system=yum", "-m", "-1"}, args...))
		assert.Equal(t, CheckExitCritical, res.State)

		raw, err := os.ReadFile(argsFile)
		require.NoError(t, err)
		assert.Contains(t, string(raw), want)
	}

	// the shell consumes the single quotes, so the args are logged unquoted
	run(nil, "--setopt=*.skip_if_unavailable=False")
	run([]string{"--skip-unavailable"}, "--setopt=*.skip_if_unavailable=True")
	run([]string{"exclude=repoA,repoB"}, "--setopt=repoA.enabled=0")

	argsFile := mockYUMUtility(t, yumOutput, "", 100)
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	snc.RunCheck("check_os_updates", []string{"--system=yum", "-m", "-1", "exclude=repoA"})
	raw, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "--setopt=repoA.enabled=0")
	assert.NotContains(t, string(raw), "repoB.enabled")

	StopTestAgent(t, snc)
}

func TestCheckAPTMetadataAge(t *testing.T) {
	snc := StartTestAgent(t, "")
	defer StopTestAgent(t, snc)
	mockAPTUtility(t, "")

	origListsDir := aptSystemListsDir
	defer func() { aptSystemListsDir = origListsDir }()
	aptSystemListsDir = t.TempDir()

	metaFile := filepath.Join(aptSystemListsDir, "example_Packages")
	require.NoError(t, os.WriteFile(metaFile, []byte("data"), 0o600))
	oldTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(metaFile, oldTime, oldTime))

	res := snc.RunCheck("check_os_updates", []string{"--system=apt", "--max-metadata-age=1h"})
	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Contains(t, string(res.BuildPluginOutput()), "exceeds max age")

	require.NoError(t, os.Chtimes(metaFile, time.Now(), time.Now()))
	res = snc.RunCheck("check_os_updates", []string{"--system=apt", "--max-metadata-age=1h"})
	assert.NotEqual(t, CheckExitUnknown, res.State)
}

func TestCheckYUMMetadataAge(t *testing.T) {
	snc := StartTestAgent(t, "")
	defer StopTestAgent(t, snc)
	mockYUMUtility(t, "", "", 0)

	origCacheDirs := yumSystemCacheDirs
	defer func() { yumSystemCacheDirs = origCacheDirs }()
	yumSystemCacheDirs = []string{t.TempDir()}

	metaFile := filepath.Join(yumSystemCacheDirs[0], "repomd.xml")
	require.NoError(t, os.WriteFile(metaFile, []byte("data"), 0o600))
	oldTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(metaFile, oldTime, oldTime))

	res := snc.RunCheck("check_os_updates", []string{"--system=yum", "--max-metadata-age=1h"})
	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Contains(t, string(res.BuildPluginOutput()), "exceeds max age")

	require.NoError(t, os.Chtimes(metaFile, time.Now(), time.Now()))
	res = snc.RunCheck("check_os_updates", []string{"--system=yum", "--max-metadata-age=1h"})
	assert.NotEqual(t, CheckExitUnknown, res.State)
}

func TestNewestMTimePermissionErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("cannot simulate permission errors as root")
	}

	// Permission errors are ignored when readable (and newer) files exist
	base := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(base, "meta"), []byte("x"), 0o600))
	blocked := filepath.Join(base, "blocked")
	require.NoError(t, os.Mkdir(blocked, 0o000))
	t.Cleanup(func() { require.NoError(t, os.Chmod(blocked, 0o755)) })

	newest, err := newestMTime(base)
	require.NoError(t, err)
	assert.False(t, newest.IsZero())

	// With no readable files, the permission error is included in the message
	empty := t.TempDir()
	blockedEmpty := filepath.Join(empty, "blocked")
	require.NoError(t, os.Mkdir(blockedEmpty, 0o000))
	t.Cleanup(func() { require.NoError(t, os.Chmod(blockedEmpty, 0o755)) })

	_, err = newestMTime(empty)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no metadata files found")
	assert.Contains(t, err.Error(), "permission denied")
}

func TestDedupeListData(t *testing.T) {
	entries := []map[string]string{
		{"package": "pkg1", "arch": "amd64", "security": "0"},
		{"package": "pkg1", "arch": "amd64", "security": "1"},
		{"package": "pkg2", "arch": "i386", "security": "0"},
		{"package": "pkg2", "arch": "i386", "security": "1"},
		{"package": "pkg3", "arch": "amd64", "security": "0"},
	}

	result := dedupeListData(entries)

	require.Len(t, result, 3)
	assert.Equal(t, "1", result[0]["security"])
	assert.Equal(t, "1", result[1]["security"])
	assert.Equal(t, "0", result[2]["security"])
}

func mockYUMUtility(t *testing.T, stdout, stderr string, exitCode int) string {
	t.Helper()

	tmpPath := MockSystemUtilities(t, map[string]string{"yum": ""})
	argsFile := filepath.Join(t.TempDir(), "yum-args")
	t.Setenv("YUM_ARGS_FILE", argsFile)

	script := fmt.Sprintf(`#!/bin/sh
for arg do
    printf '<%%s>' "$arg" >> "$YUM_ARGS_FILE"
done
printf '\n' >> "$YUM_ARGS_FILE"
cat <<'YUM_STDOUT'
%s
YUM_STDOUT
cat >&2 <<'YUM_STDERR'
%s
YUM_STDERR
exit %d
`, stdout, stderr, exitCode)
	yumPath := filepath.Join(tmpPath, "yum")
	err := os.WriteFile(yumPath, []byte(script), 0o600)
	require.NoError(t, err)
	err = os.Chmod(yumPath, 0o700)
	require.NoError(t, err)

	return argsFile
}

func mockAPTUtility(t *testing.T, upgradeOutput string) string {
	t.Helper()

	tmpPath := MockSystemUtilities(t, map[string]string{"apt-get": ""})
	argsFile := filepath.Join(t.TempDir(), "apt-args")
	t.Setenv("APT_ARGS_FILE", argsFile)

	script := fmt.Sprintf(`#!/bin/sh
for arg do
    printf '<%%s>' "$arg" >> "$APT_ARGS_FILE"
done
printf '\n' >> "$APT_ARGS_FILE"
if [ "$1" = upgrade ]; then
    cat <<'APT_STDOUT'
%s
APT_STDOUT
fi
`, upgradeOutput)
	aptPath := filepath.Join(tmpPath, "apt-get")
	err := os.WriteFile(aptPath, []byte(script), 0o600)
	require.NoError(t, err)
	err = os.Chmod(aptPath, 0o700)
	require.NoError(t, err)

	return argsFile
}
