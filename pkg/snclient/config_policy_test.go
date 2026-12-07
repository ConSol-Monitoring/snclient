package snclient

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testPolicy(t *testing.T, allow, deny string) *remotePolicy {
	t.Helper()
	conf := NewConfig(false)
	require.NoError(t, conf.ParseINI("[/settings/remote config policy]\nallow = "+allow+"\ndeny = "+deny+"\n", "test", nil))
	policy, ok, err := newRemotePolicy(conf)
	require.NoError(t, err)
	require.True(t, ok)

	return policy
}

func TestRemotePolicy(t *testing.T) {
	policy := testPolicy(t, "/settings/log:level, /settings/check/*:*", "/settings/check/files:*")
	require.NoError(t, policy.checkINI("a.ini", "[/settings/log]\nlevel = debug\n"))
	require.NoError(t, policy.checkINI("a.ini", "[/settings/check/multi]\nmax checks = 5\n"))
	require.Error(t, policy.checkINI("a.ini", "[/settings/check/files]\nmax files limit = 5\n"), "deny wins")
	require.Error(t, policy.checkINI("a.ini", "[/settings/OpAMP]\nurl = https://x\n"), "not allowed")
	require.Error(t, policy.checkINI("a.ini", "[/includes]\nx = /etc/passwd\n"), "includes")
	require.Error(t, policy.checkINI("a.ini", "[/settings/log]\nlevel = debug\n[/settings/external scripts/scripts]\nx = y\n"), "later section")
}

func TestEffectiveINIAndSources(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.ini")
	require.NoError(t, os.WriteFile(file, []byte("# c\n[/settings/log]\nlevel = debug\n[/settings/WEB/server]\npassword = secret\nhostname = h1\n[/settings/external scripts/scripts]\nx = rm\n"), 0o600))

	conf := NewConfig(true)
	require.NoError(t, conf.ReadINI(file, nil))
	assert.Equal(t, "[/settings/WEB/server]\npassword = <redacted>\n[/settings/log]\nlevel = debug\n", string(conf.EffectiveINI()))
	require.Len(t, conf.sources, 1)

	// comments change only the file digest
	before := string(conf.EffectiveINI())
	conf2 := NewConfig(true)
	require.NoError(t, os.WriteFile(file, []byte("[/settings/log]\nlevel = debug\n[/settings/WEB/server]\npassword = secret\n"), 0o600))
	require.NoError(t, conf2.ReadINI(file, nil))
	assert.Equal(t, before, string(conf2.EffectiveINI()))
	assert.NotEqual(t, conf.sources[0].SHA256, conf2.sources[0].SHA256)
}
