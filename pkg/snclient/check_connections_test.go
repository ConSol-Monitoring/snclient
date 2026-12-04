//go:build linux || windows || darwin

package snclient

import (
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckConnections(t *testing.T) {
	snc := StartTestAgent(t, "")

	res := snc.RunCheck("check_connections", []string{"warn=established >= 10000", "crit=established >= 20000"})
	assert.Equalf(t, CheckExitOK, res.State, "state OK")
	assert.Containsf(t, string(res.BuildPluginOutput()), "OK - total connections: ", "output matches")

	res = snc.RunCheck("check_connections", []string{"warn=total <= 0", "crit=total <= 0"})
	assert.Equalf(t, CheckExitOK, res.State, "state OK")
	assert.Containsf(t, string(res.BuildPluginOutput()), "OK - total connections: ", "output matches")

	StopTestAgent(t, snc)
}

func TestCheckConnectionsPort(t *testing.T) {
	snc := StartTestAgent(t, "")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	conn, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)

	res := snc.RunCheck("check_connections", []string{fmt.Sprintf("filter=lport=%s", port)})
	assert.Equalf(t, CheckExitOK, res.State, "state OK")
	assert.Containsf(t, string(res.BuildPluginOutput()), "OK - total connections: 2", "listener and accepted connection match")

	res = snc.RunCheck("check_connections", []string{"filter=lport=" + port})
	assert.Containsf(t, string(res.BuildPluginOutput()), "'listen'=1;", "listening socket is counted")

	res = snc.RunCheck("check_connections", []string{"filter=lport=1 and rport=1"})
	assert.Containsf(t, string(res.BuildPluginOutput()), "OK - total connections: 0", "no connection matches")

	StopTestAgent(t, snc)
}
