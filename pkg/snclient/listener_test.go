package snclient

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListenerConfig(t *testing.T) {
	conf := &ConfigSection{
		data: ConfigData{
			"port":          "8080",
			"bind to":       "*",
			"allowed hosts": "localhost, [::1], 127.0.0.1, 192.168.123.0/24",
			"use ssl":       "false",
		},
	}

	listen := Listener{}
	err := listen.setListenConfig(conf)
	require.NoErrorf(t, err, "setListenConfig should not return an error")

	ahc, err := NewAllowedHostConfig(conf)
	require.NoErrorf(t, err, "allowed host config parsed")

	for _, check := range []struct {
		expect bool
		addr   string
	}{
		{true, "127.0.0.1"},
		{false, "127.0.0.2"},
		{true, "192.168.123.1"},
		{false, "192.168.125.5"},
	} {
		assert.Equalf(t, check.expect, ahc.Check(t.Context(), check.addr), "CheckAllowedHosts(%s) -> %v", check.addr, check.expect)
	}
}

func TestListenerAllowedHostDNS(t *testing.T) {
	if testing.Short() {
		t.Skip("requires public DNS")
	}

	conf := &ConfigSection{data: ConfigData{"allowed hosts": "one.one.one.one"}}
	ahc, err := NewAllowedHostConfig(conf)
	require.NoError(t, err)
	assert.True(t, ahc.Check(t.Context(), "1.1.1.1"))
}

func TestListenerSharedPort(t *testing.T) {
	config := `
	[/modules]
	WEBServer = enabled
	ExporterExporterServer = enabled
	PrometheusServer = enabled

	[/settings/WEB/server]
	port = 0
	use ssl = false

	[/settings/Prometheus/server]
	port = 0
	use ssl = false

	[/settings/ExporterExporter/server]
	port = ${/settings/WEB/server/port}
	use ssl = ${/settings/WEB/server/use ssl}
	`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)
	testPort := testListenerPort(t, snc)
	handler, ok := snc.Listeners.Get(":0").(RequestHandler)
	require.True(t, ok)
	assert.Len(t, handler.Listener().handler, 3)

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", testPort), 10*time.Second)
	require.NoErrorf(t, err, "connection established")
	require.NoError(t, conn.Close())
}
