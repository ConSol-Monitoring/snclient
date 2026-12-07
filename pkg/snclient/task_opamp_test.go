package snclient

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func opampTestHandler(t *testing.T) (*AgentRunSet, *OpAMPHandler) {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, "snclient.ini")
	content := `[/modules]
OpAMPClient = enabled

[/settings/OpAMP]
url = https://localhost:9999/opamp
state dir = ` + dir + `

[/settings/remote config policy]
allow = /settings/log:level, /settings/external scripts:allow arguments
deny = /settings/OpAMP:*
`

	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	snc := NewAgentSimple(&AgentFlags{Mode: ModeServer, ConfigFiles: []string{file}})
	files, _ := snc.FindConfigFiles()
	initSet, err := snc.ReadConfiguration(files)
	require.NoError(t, err)
	handler := &OpAMPHandler{
		snc:      snc,
		runSet:   initSet,
		conf:     initSet.config,
		section:  initSet.config.Section("/settings/OpAMP"),
		stateDir: filepath.Join(dir, "opamp"),
	}
	require.NoError(t, os.MkdirAll(handler.stateDir, 0o700))

	return initSet, handler
}

func offerConfig(files map[string]string) *protobufs.AgentRemoteConfig {
	cfg := &protobufs.AgentConfigMap{ConfigMap: map[string]*protobufs.AgentConfigObject{}}
	for name, body := range files {
		cfg.ConfigMap[name] = &protobufs.AgentConfigObject{Body: []byte(body)}
	}

	return &protobufs.AgentRemoteConfig{Config: cfg}
}

// loadedLevel re-reads the main config with the pushed files and returns the log level.
func loadedLevel(t *testing.T, handler *OpAMPHandler) string {
	t.Helper()
	conf, err := handler.snc.ReadConfiguration(handler.runSet.files)
	require.NoError(t, err)
	val, ok := conf.config.Section("/settings/log").GetString("level")
	require.True(t, ok)

	return val
}

func TestOpAMPApplyRemoteConfig(t *testing.T) {
	initSet, handler := opampTestHandler(t)
	require.NoError(t, handler.applyRemoteConfig(offerConfig(map[string]string{"10-log.ini": "[/settings/log]\nlevel = debug\n"})))
	assert.Equal(t, "debug", loadedLevel(t, handler))
	val, _ := initSet.config.Section("/settings/log").GetString("level")
	assert.Equal(t, "info", val)
}

func TestOpAMPApplyRemoteConfigRejects(t *testing.T) {
	_, handler := opampTestHandler(t)
	require.Error(t, handler.applyRemoteConfig(offerConfig(map[string]string{"evil.ini": "[/settings/OpAMP]\nurl = https://evil\n"})), "policy violation")
	require.Error(t, handler.applyRemoteConfig(offerConfig(map[string]string{"bad/dir.ini": "[/settings/log]\nlevel = info\n"})), "no directory components")
	require.Error(t, handler.applyRemoteConfig(offerConfig(map[string]string{"broken.ini": "[/settings/log]\nlevel\n"})), "parse error")
	require.Error(t, handler.applyRemoteConfig(offerConfig(map[string]string{"type.ini": "[/settings/external scripts]\nallow arguments = maybe\n"})), "type error")
	_, err := os.Stat(handler.stateDir + "/config")
	assert.True(t, os.IsNotExist(err), "rejected set is not staged")
	assert.Equal(t, "info", loadedLevel(t, handler), "running config survives a rejection")
}
