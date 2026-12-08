package snclient

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckMultiTCPPerformanceData(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)

	snc := StartTestAgent(t, "[/modules]\nCheckBuiltinPlugins = enabled\n")
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{
		"command[P01]=check_tcp -H 127.0.0.1 -p " + port + " -t 2",
		"command[P02]=check_dummy 2 'TCP CRITICAL - connection failed'",
		"crit=ok_count eq 0",
	})
	assert.Equal(t, CheckExitOK, res.State)
	assert.Contains(t, res.Output, "2 plugins checked: 1 ok, 0 warning, 1 critical, 0 unknown")
	require.Len(t, res.Metrics, 8)
	assert.Equal(t, "P01::time", res.Metrics[0].Key())
	assert.Equal(t, "s", res.Metrics[0].Unit)
	assert.True(t, res.Metrics[0].SkipStateCheck)
	assert.Equal(t, "time", res.Metrics[7].Key())
	firstLine, _, _ := strings.Cut(string(res.BuildPluginOutput()), "\n")
	assert.Contains(t, firstLine, "'P01::time'=")
	assert.Contains(t, res.Details, "[P01] TCP OK -")
	assert.NotContains(t, res.Details, "|")
}

func TestCheckMultiPerformanceData(t *testing.T) {
	config := `
[/modules]
CheckExternalScripts = enabled

[/settings/external scripts/alias]
parsed = check_dummy 0 'OK | time=0.003234s;1;2;0;10'

[/settings/external scripts/alias/ignored]
command = check_dummy 0 'OK | time=0.003234s;1;2;0;10'
ignore perfdata = yes

[/settings/check/multi/inner]
command[leaf] = check_dummy 0 'OK | time=0.003234s;1;2;0;10'
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	for _, testCase := range []struct {
		name         string
		args         []string
		metric       string
		details      string
		metricsCount int
	}{
		{
			name:         "raw",
			args:         []string{"command[child]=check_dummy 0 'OK | time=0.003234s;1;2;0;10'"},
			metric:       "'child::time'=0.003234s;1;2;0;10",
			details:      "[child] OK",
			metricsCount: 8,
		},
		{
			name:         "already parsed",
			args:         []string{"command[child]=parsed"},
			metric:       "'child::time'=0.003234s;1;2;0;10",
			details:      "[child] OK",
			metricsCount: 8,
		},
		{
			name:         "ignored",
			args:         []string{"command[child]=ignored"},
			details:      "[child] OK | time=0.003234s;1;2;0;10",
			metricsCount: 7,
		},
		{
			name: "filtered",
			args: []string{
				"command[visible]=check_dummy 0 OK",
				"command[hidden]=check_dummy 0 'OK | time=0.003234s;1;2;0;10'",
				"filter=name eq 'visible'",
			},
			details:      "[visible] OK",
			metricsCount: 7,
		},
		{
			name:         "nested",
			args:         []string{"command[outer]=check_multi config=inner"},
			metric:       "'outer::leaf::time'=0.003234s;1;2;0;10",
			details:      "[outer] OK - 1 plugins checked, 1 ok\n[leaf] OK",
			metricsCount: 15,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			res := snc.RunCheck("check_multi", testCase.args)
			assert.Equal(t, CheckExitOK, res.State)
			assert.Len(t, res.Metrics, testCase.metricsCount)
			assert.Equal(t, testCase.details, res.Details)
			if testCase.metric != "" {
				firstLine, _, _ := strings.Cut(string(res.BuildPluginOutput()), "\n")
				assert.Contains(t, firstLine, testCase.metric)
			}
		})
	}
}

func TestCheckMultiLineContinuation(t *testing.T) {
	config := `
[/settings/check/multi/multiline]
command[ok] = check_dummy \
          0 \
          'multiline ok'
command[warning] = check_dummy \
          1 \
          'multiline warning'
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{"config=multiline"})
	assert.Equal(t, CheckExitWarning, res.State)
	assert.Contains(t, res.Output, "2 plugins checked: 1 ok, 1 warning, 0 critical, 0 unknown")
	assert.Contains(t, res.Details, "[ok] multiline ok")
	assert.Contains(t, res.Details, "[warning] multiline warning")
}

func TestCheckMultiInline(t *testing.T) {
	config := `
[/modules]
CheckMulti = enabled
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	// 1. Basic inline checks with mandatory tags - all OK
	res := snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 0 'dummy ok 1'",
		"command[d2]=check_dummy 0 'dummy ok 2'",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK")
	assert.Contains(t, res.Output, "2 plugins checked, 2 ok")
	assert.Contains(t, res.Details, "[d1] dummy ok 1")
	assert.Contains(t, res.Details, "[d2] dummy ok 2")

	// 2. Inline checks with warning and critical (default thresholds)
	res = snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 0 'dummy ok'",
		"command[d2]=check_dummy 1 'dummy warn'",
	})
	assert.Equalf(t, CheckExitWarning, res.State, "state WARNING")
	assert.Contains(t, res.Output, "2 plugins checked: 1 ok, 1 warning, 0 critical, 0 unknown")

	res = snc.RunCheck("check_multi", []string{
		"command[test1]=check_dummy 1 WARN",
		"warn=none",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK when warning threshold is none")
	assert.Contains(t, res.Output, "OK - 1 plugins checked: 0 ok, 1 warning, 0 critical, 0 unknown - test1: WARN")

	res = snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 0 'dummy ok'",
		"command[d2]=check_dummy 2 'dummy crit'",
	})
	assert.Equalf(t, CheckExitCritical, res.State, "state CRITICAL")
	assert.Contains(t, res.Output, "2 plugins checked: 1 ok, 0 warning, 1 critical, 0 unknown")

	// 3. Custom conditions: warn=none crit=ok_count ne 2
	res = snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 0 'dummy 1'",
		"command[d2]=check_dummy 0 'dummy 2'",
		"warn=none",
		"crit=ok_count ne 2",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK when ok_count == 2")

	res = snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 0 'dummy 1'",
		"command[d2]=check_dummy 1 'dummy 2'",
		"warn=none",
		"crit=ok_count ne 2",
	})
	assert.Equalf(t, CheckExitCritical, res.State, "state CRITICAL when ok_count != 2")

	// 4. Custom condition on entry attribute: critical=name eq 'alias2' and state=2
	res = snc.RunCheck("check_multi", []string{
		"command[alias1]=check_dummy 2 'crit 1'",
		"command[alias2]=check_dummy 0 'ok 2'",
		"warn=none",
		"crit=name eq 'alias2' and state=2",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK when alias2 is not in state 2")

	res = snc.RunCheck("check_multi", []string{
		"command[alias1]=check_dummy 0 'ok 1'",
		"command[alias2]=check_dummy 2 'crit 2'",
		"warn=none",
		"crit=name eq 'alias2' and state=2",
	})
	assert.Equalf(t, CheckExitCritical, res.State, "state CRITICAL when alias2 is in state 2")

	// 5. Mandatory tag validation: missing tag & duplicate tag
	res = snc.RunCheck("check_multi", []string{
		"command=check_dummy 0 'ok'",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN when command has no tag")
	assert.Contains(t, res.Output, "command argument requires a unique tag")

	res = snc.RunCheck("check_multi", []string{
		"command[dup]=check_dummy 0 'ok 1'",
		"command[dup]=check_dummy 0 'ok 2'",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN when command tag is duplicated")
	assert.Contains(t, res.Output, "duplicate command tag: dup")

	// 6. Unknown/inline checks restriction (cannot run arbitrary external commands inline)
	res = snc.RunCheck("check_multi", []string{
		"command[ext]=/bin/nonexistent_or_external_script -H 123",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN for unregistered inline command")
	assert.Equal(t, "UNKNOWN - unknown check command: /bin/nonexistent_or_external_script (inline checks only support existing check commands)", res.Output)

	// 7. Severity hierarchy: UNKNOWN > CRITICAL > WARNING > OK
	res = snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 0 'ok'",
		"command[d2]=check_dummy 3 'unknown check'",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN when child check is unknown by default")

	res = snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 1 'warn check'",
		"command[d2]=check_dummy 3 'unknown check'",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN takes precedence over WARNING")

	res = snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 2 'crit check'",
		"command[d2]=check_dummy 3 'unknown check'",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN takes precedence over CRITICAL")
}

func TestCheckMultiNastyCharacters(t *testing.T) {
	config := `
[/modules]
CheckMulti = enabled
CheckExternalScripts = enabled

[/settings/external scripts/scripts/check_external]
command = /does/not/exist $ARG1$
allow arguments = true
allow nasty characters = false

[/settings/external scripts/scripts/check_external_no_args]
command = /does/not/exist
allow arguments = false
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{
		"command[external]=check_external_no_args safe",
	})
	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Contains(t, res.BuildOutputString(), "request contained arguments")

	for _, arg := range []string{"bad$value", "bad|value", "bad&value", "bad>value", "bad<value", "bad;value"} {
		t.Run(arg, func(t *testing.T) {
			res := snc.RunCheck("check_multi", []string{
				"command[external]=check_external " + arg,
			})
			assert.Equal(t, CheckExitUnknown, res.State)
			assert.Contains(t, res.BuildOutputString(), "request contained illegal characters")
		})
	}
}

func TestCheckMultiDefaultEnabled(t *testing.T) {
	snc := StartTestAgent(t, "")
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 0 'default enabled'",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK when CheckMulti is enabled by default")
}

func TestCheckMultiFilter(t *testing.T) {
	snc := StartTestAgent(t, "")
	defer StopTestAgent(t, snc)

	commands := []string{
		"command[check_dummy1]=check_dummy 2 'CRITICAL - errors found'",
		"command[check_dummy2]=check_dummy 1 'WARNING - small problem found'",
		"critical=problem_count gt 0",
	}

	res := snc.RunCheck("check_multi", append(commands, "filter=output like 'CRIT'"))
	assert.Equal(t, CheckExitCritical, res.State)
	assert.Equal(t, "CRITICAL - 1 plugins checked: 0 ok, 0 warning, 1 critical, 0 unknown - check_dummy1: CRITICAL - errors found", res.Output)
	assert.Equal(t, "[check_dummy1] CRITICAL - errors found", res.Details)
	assert.NotContains(t, res.BuildOutputString(), "small problem found")

	res = snc.RunCheck("check_multi", append(commands,
		"filter=output like 'problem'",
		"long-detail-syntax=%(tag): %(shortoutput)",
	))
	assert.Equal(t, CheckExitCritical, res.State)
	assert.Equal(t, "CRITICAL - 1 plugins checked: 0 ok, 1 warning, 0 critical, 0 unknown - check_dummy2: WARNING - small problem found", res.Output)
	assert.Equal(t, "check_dummy2: WARNING - small problem found", res.Details)
	assert.NotContains(t, res.BuildOutputString(), "errors found")

	res = snc.RunCheck("check_multi", append(commands, "filter=output like 'missing'"))
	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Equal(t, "UNKNOWN - no checks executed", res.Output)
	assert.Empty(t, res.Details)
	assert.NotContains(t, res.BuildOutputString(), "errors found")
	assert.NotContains(t, res.BuildOutputString(), "small problem found")

	res = snc.RunCheck("check_multi", []string{
		"command[visible]=check_dummy 0 'OK'",
		"command[hidden]=check_dummy 2 'CRITICAL'",
		"warning=none",
		"unknown=none",
		"critical=name eq 'hidden' and state=2",
		"filter=name eq 'visible'",
	})
	assert.Equal(t, CheckExitOK, res.State)
	assert.Equal(t, "OK - 1 plugins checked, 1 ok", res.Output)
	assert.Equal(t, "[visible] OK", res.Details)
	assert.NotContains(t, res.BuildOutputString(), "hidden")
}

func TestCheckMultiGlobalTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses the Unix sleep command")
	}

	config := `
[/modules]
CheckMulti = enabled

[/settings/default]
timeout = 1

[/settings/external scripts]
timeout = 5

[/settings/check/multi/timeout]
command[slow] = sleep 3; echo OK
command[never] = check_dummy 0 'must not run'
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{
		"config=timeout",
	})

	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Equal(t, "UNKNOWN - check_multi timed out after 1s", res.Output)
	assert.Contains(t, res.Details, "[slow] timed out after 1s (reached check_multi timeout of 1s)")
	assert.NotContains(t, res.BuildOutputString(), "must not run")
}

func TestCheckMultiGlobalTimeoutPreservesLiteralChildOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses the Unix sleep command")
	}

	config := `
[/modules]
CheckMulti = enabled

[/settings/default]
timeout = 1

[/settings/check/multi/timeout]
command[literal] = check_dummy 0 '%(count) {{ IF condition }}literal{{ END }}'
command[slow] = sleep 3
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{"config=timeout"})

	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Contains(t, res.Details, "[literal] %(count) {{ IF condition }}literal{{ END }} (took ")
}

func TestCheckMultiCustomScriptTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses the Unix sleep command")
	}

	config := `
[/modules]
CheckMulti = enabled

[/settings/default]
timeout = 5

[/settings/external scripts]
timeout = 1

[/settings/check/multi/timeout]
command[slow] = sleep 5
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{
		"config=timeout",
	})

	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Contains(t, res.Output, "UNKNOWN - 1 plugins checked: 0 ok, 0 warning, 0 critical, 1 unknown - slow: UNKNOWN - script run into timeout after 1s")
	assert.Contains(t, res.Details, "[slow] UNKNOWN - script run into timeout after 1s (reached external scripts timeout of 1s)")
	assert.NotContains(t, res.Details, "(took ")
}

func TestCheckMultiNamedExternalScriptUsesParentTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses the Unix sleep command")
	}

	config := `
[/modules]
CheckMulti = enabled
CheckExternalScripts = enabled

[/settings/default]
timeout = 3

[/settings/external scripts]
timeout = 2

[/settings/external scripts/scripts]
check_ext = sleep 10

[/settings/check/multi/timeout]
command[check_ext1] = check_ext
command[check_ext2] = check_ext
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{"config=timeout"})

	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Equal(t, "UNKNOWN - check_multi timed out after 3s", res.Output)
	assert.Contains(t, res.Details, "[check_ext1] UNKNOWN - script run into timeout after 2s (took ")
	assert.Contains(t, res.Details, "[check_ext2] timed out after 1s (reached check_multi timeout of 3s)")
}

func TestCheckMultiLaterChildUsesRemainingTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses the Unix sleep command")
	}

	config := `
[/modules]
CheckMulti = enabled

[/settings/default]
timeout = 3

[/settings/external scripts]
timeout = 10

[/settings/check/multi/timeout]
command[check1] = /bin/sh -c 'sleep 1; echo OK'
command[check2] = sleep 4
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{
		"config=timeout",
	})

	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Equal(t, "UNKNOWN - check_multi timed out after 3s", res.Output)
	assert.Regexp(t, `\[check1\] OK \(took 1(?:\.\d+)?s\)`, res.Details)
	assert.Contains(t, res.Details, "[check2] timed out after 2s (reached check_multi timeout of 3s)")
}

func TestCheckMultiScenarioGlobalTimeoutPartialExecution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses the Unix sleep command")
	}

	config := `
[/modules]
CheckMulti = enabled

[/settings/default]
timeout = 3

[/settings/external scripts]
timeout = 10

[/settings/check/multi/scenario1]
command[check1] = /bin/sh -c 'sleep 1; echo OK'
command[check2] = sleep 4
command[check3] = check_dummy 0 'check 3'
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{
		"config=scenario1",
	})

	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Equal(t, "UNKNOWN - check_multi timed out after 3s", res.Output)
	assert.Regexp(t, `\[check1\] OK \(took 1(?:\.\d+)?s\)`, res.Details)
	assert.Contains(t, res.Details, "[check2] timed out after 2s (reached check_multi timeout of 3s)")
	assert.NotContains(t, res.Details, "[check3]")
}

func TestCheckMultiScenarioExternalTimeoutSummaryAndDetails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses the Unix sleep command")
	}

	config := `
[/modules]
CheckMulti = enabled

[/settings/default]
timeout = 5

[/settings/external scripts]
timeout = 2

[/settings/check/multi/scenario2]
command[check_drivesize] = check_dummy 0 'OK - All 1 drive(s) are ok'
command[check_ext1] = sleep 4
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{
		"config=scenario2",
	})

	assert.Equal(t, CheckExitUnknown, res.State)
	assert.Equal(t, "UNKNOWN - 2 plugins checked: 1 ok, 0 warning, 0 critical, 1 unknown - unknown(check_ext1: UNKNOWN - script run into timeout after 2s)", res.Output)
	assert.Contains(t, res.Details, "[check_drivesize] OK - All 1 drive(s) are ok")
	assert.Contains(t, res.Details, "[check_ext1] UNKNOWN - script run into timeout after 2s (reached external scripts timeout of 2s)")
	assert.NotContains(t, res.Details, "(took ")
}

func TestCheckMultiPreservesLiteralChildOutput(t *testing.T) {
	snc := StartTestAgent(t, "")
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{
		"command[child]=check_dummy 0 '%(count) {{ IF condition }}literal{{ END }}'",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK for literal child output")
	assert.Contains(t, res.Details, "%(count) {{ IF condition }}literal{{ END }}")
}

func TestTaggedNonCommandArgumentRejected(t *testing.T) {
	snc := StartTestAgent(t, "")
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_files", []string{"path[x]=/tmp"})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN for tagged non-command argument")
	assert.Contains(t, res.Output, "does not support tags")
}

func TestCheckMultiPriorityThreshold(t *testing.T) {
	config := `
[/modules]
CheckMulti = enabled
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	args := []string{
		"command[prio]=check_dummy 2 'priority critical'",
		"command[dummy2]=check_dummy 0 'dummy 2'",
		"command[dummy3]=check_dummy 0 'dummy 3'",
		"warn=none",
		"unknown=none",
		"crit=name eq 'prio' and state ne '0'",
	}
	res := snc.RunCheck("check_multi", args)
	assert.Equalf(t, CheckExitCritical, res.State, "state CRITICAL when prio is not OK")
	assert.Contains(t, res.Details, "[prio] priority critical")

	res = snc.RunCheck("check_multi", []string{
		"command[prio]=check_dummy 0 'priority ok'",
		"command[dummy2]=check_dummy 3 'dummy 2 unknown'",
		"command[dummy3]=check_dummy 2 'dummy 3 critical'",
		"warn=none",
		"unknown=none",
		"crit=name eq 'prio' and state ne '0'",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK when only non-prio checks are problems")
	assert.Contains(t, res.Details, "[dummy2] dummy 2 unknown")
	assert.Contains(t, res.Details, "[dummy3] dummy 3 critical")
}

func TestCheckMultiLimits(t *testing.T) {
	config := `
[/modules]
CheckMulti = enabled

[/settings/check/multi]
max checks = 4

[/settings/check/multi/nested]
command[d1] = check_dummy 0 'nested 1'
command[d2] = check_dummy 0 'nested 2'
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	// Under limit: 2 checks
	res := snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 0 'ok 1'",
		"command[d2]=check_dummy 0 'ok 2'",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK for 2 checks")

	// Exceeds limit: 5 checks
	res = snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 0 'ok 1'",
		"command[d2]=check_dummy 0 'ok 2'",
		"command[d3]=check_dummy 0 'ok 3'",
		"command[d4]=check_dummy 0 'ok 4'",
		"command[d5]=check_dummy 0 'ok 5'",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN when exceeding max checks")
	assert.Equal(t, "UNKNOWN - number of checks (5) exceeds max checks limit (4)", res.Output)

	// Nested checks share the same cumulative execution count.
	res = snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 0 'outer 1'",
		"command[d2]=check_dummy 0 'outer 2'",
		"command[nested]=check_multi config=nested",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN when nested checks exceed max checks")
	assert.Contains(t, res.Details, "number of checks (5) exceeds max checks limit (4)")
}

func TestCheckMultiDisabled(t *testing.T) {
	config := `
[/modules]
CheckMulti = disabled
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{
		"command[d1]=check_dummy 0 'ok 1'",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN when module is disabled")
	assert.Equal(t, "UNKNOWN - module CheckMulti is not enabled in /modules section", res.Output)
}

func TestCheckMultiRecursionLimit(t *testing.T) {
	config := `
[/modules]
CheckMulti = enabled

[/settings/check/multi/depth0]
command[next] = check_multi config=depth1

[/settings/check/multi/depth1]
command[next] = check_multi config=depth2

[/settings/check/multi/depth2]
command[next] = check_multi config=depth3

[/settings/check/multi/depth3]
command[next] = check_multi config=depth4

[/settings/check/multi/depth4]
command[next] = check_multi config=depth5

[/settings/check/multi/depth5]
command[next] = check_multi config=depth6
`
	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_multi", []string{"config=depth0"})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN when exceeding recursion limit")
	assert.Contains(t, res.BuildOutputString(), "UNKNOWN - recursion limit exceeded for check_multi")
}

func TestCheckMultiConfigVariables(t *testing.T) {
	snc := StartTestAgent(t, `
[/settings/check/multi/defaults]
var[abc] = default value
command[test] = check_dummy 0 '$abc$ / $abc$'

[/settings/check/multi/required]
required vars = abc, host
var[host] = localhost
command[test] = check_dummy 0 '$abc$@$host$'

[/settings/check/multi/literal]
command[test] = check_dummy 0 '$VALUE$'
`)
	defer StopTestAgent(t, snc)

	tests := []struct {
		name   string
		args   []string
		state  int64
		output string
	}{
		{"default", []string{"config=defaults"}, CheckExitOK, "[test] default value / default value"},
		{"override", []string{"config=defaults", "var[abc]=new value"}, CheckExitOK, "[test] new value / new value"},
		{"required missing", []string{"config=required"}, CheckExitUnknown, "missing required variable: abc"},
		{"required supplied", []string{"config=required", "var[abc]=value"}, CheckExitOK, "[test] value@localhost"},
		{"undeclared", []string{"config=literal"}, CheckExitOK, "[test] $VALUE$"},
		{"undeclared override", []string{"config=literal", "var[VALUE]=$(ignored)"}, CheckExitOK, "[test] $VALUE$"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			res := snc.RunCheck("check_multi", test.args)
			assert.Equal(t, test.state, res.State)
			assert.Contains(t, res.BuildOutputString(), test.output)
			if test.state == CheckExitUnknown {
				assert.Empty(t, res.Details)
			}
		})
	}
}

func TestCheckMultiRejectsUnsafeVariableValues(t *testing.T) {
	snc := StartTestAgent(t, `
[/settings/check/multi/injection]
var[VALUE] = safe default
command[external] = /does/not/exist '$VALUE$'
`)
	defer StopTestAgent(t, snc)

	values := []string{
		"safe; echo INJECTED", "$(echo INJECTED)", "`echo INJECTED`",
		"safe & echo INJECTED", "safe | echo INJECTED", "safe > file", "safe < file",
		"safe' 'extra", `safe" "extra`, `safe\ extra`,
		"%COMSPEC%", "!COMSPEC!", "safe^&echo INJECTED", "(echo INJECTED)",
		"$OTHER$", "*", "?", "~", "#", "[abc]", "{a,b}",
		"safe\nextra", "safe\rextra", "safe\textra", "safe\x00extra", "safe\x1bextra",
	}
	for _, value := range values {
		t.Run(fmt.Sprintf("%q", value), func(t *testing.T) {
			res := snc.RunCheck("check_multi", []string{"config=injection", "var[VALUE]=" + value})
			assert.Equal(t, CheckExitUnknown, res.State)
			assert.Equal(t, "UNKNOWN - variable VALUE contains illegal characters", res.Output)
			assert.Empty(t, res.Details)
		})
	}
	if runtime.GOOS != "windows" {
		snc.config.Section("/settings/check/multi/injection").Set("command[external]", "/bin/echo '$VALUE$'")
		res := snc.RunCheck("check_multi", []string{"config=injection", "var[VALUE]=safe text 123 /path/file -arg=value@example.com:42,+"})
		assert.Equal(t, CheckExitOK, res.State)
		assert.Equal(t, "[external] safe text 123 /path/file -arg=value@example.com:42,+", res.Details)
	}
}

func TestCheckMultiConfigSection(t *testing.T) {
	// Create temporary scripts to test external scripts in config
	tmpDir := t.TempDir()
	var scriptExt string
	var script1Content, script2Content string

	if runtime.GOOS == "windows" {
		scriptExt = ".ps1"
		script1Content = `Write-Output "SCRIPT 1 OK | perf1=10;20;30"
exit 0
`
		script2Content = `Write-Output "SCRIPT 2 WARNING | perf2=50;40;60"
exit 1
`
	} else {
		scriptExt = ".sh"
		script1Content = `#!/bin/sh
echo "SCRIPT 1 OK | perf1=10;20;30"
exit 0
`
		script2Content = `#!/bin/sh
echo "SCRIPT 2 WARNING | perf2=50;40;60"
exit 1
`
	}

	script1 := filepath.Join(tmpDir, "test1"+scriptExt)
	script2 := filepath.Join(tmpDir, "test2"+scriptExt)

	err := os.WriteFile(script1, []byte(script1Content), 0o600)
	require.NoError(t, err)

	err = os.WriteFile(script2, []byte(script2Content), 0o600)
	require.NoError(t, err)

	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(script1, 0o700))
		require.NoError(t, os.Chmod(script2, 0o700))
	}

	config := fmt.Sprintf(`
[/modules]
CheckMulti = enabled

[/settings/check/multi/mycheck]
command[c1] = check_dummy 0 ok1
command[c2] = check_dummy 0 ok2

[/settings/check/multi/custom]
command[s1] = %s -H 123
command[s2] = %s -W 123

[/settings/check/multi/loop]
command[sub] = check_multi config=loop

[/settings/check/multi/loopA]
command[b] = check_multi config=loopB

[/settings/check/multi/loopB]
command[a] = check_multi config=loopA

[/settings/check/multi/inner]
command[leaf] = check_dummy 0 'nested detail'

[/settings/check/multi/duplicate]
command[foo] = check_dummy 0 first
command[ foo ] = check_dummy 0 second
`, script1, script2)

	snc := StartTestAgent(t, config)
	defer StopTestAgent(t, snc)

	// Test config=mycheck (builtin checks in config)
	res := snc.RunCheck("check_multi", []string{
		"config=mycheck",
		"warn=none",
		"crit=ok_count ne 2",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK for mycheck config")
	assert.Contains(t, res.Output, "2 plugins checked, 2 ok")

	// Test config=custom (external scripts in config)
	res = snc.RunCheck("check_multi", []string{
		"config=custom",
		"warn=problem_count gt 0",
		"crit=none",
	})
	assert.Equalf(t, CheckExitWarning, res.State, "state WARNING for custom config")
	assert.Contains(t, res.Output, "2 plugins checked: 1 ok, 1 warning, 0 critical, 0 unknown")
	assert.Contains(t, res.Details, "SCRIPT 1 OK")
	assert.Contains(t, res.Details, "SCRIPT 2 WARNING")

	// Nested detail output is included in the parent output attribute.
	res = snc.RunCheck("check_multi", []string{
		"command[nested]=check_multi config=inner",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK for nested detail output")
	assert.Contains(t, res.BuildOutputString(), "nested detail")
	assert.Contains(t, res.Details, "nested detail")

	res = snc.RunCheck("check_multi", []string{
		"config=duplicate",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN for whitespace-duplicate config tags")
	assert.Equal(t, "UNKNOWN - duplicate command tag: foo", res.Output)

	// Test direct loop detection: check_multi config=loop
	res = snc.RunCheck("check_multi", []string{
		"config=loop",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN for loop config")
	assert.Contains(t, res.Output, "loop detected")

	// Test indirect loop detection: loopA -> loopB -> loopA
	res = snc.RunCheck("check_multi", []string{
		"config=loopA",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN for indirect loop")
	assert.Contains(t, res.Output, "loop detected")

	// Test non-existing config
	res = snc.RunCheck("check_multi", []string{
		"config=doesnotexist",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN for missing config section")
	assert.Equal(t, "UNKNOWN - no checks defined in config section /settings/check/multi/doesnotexist", res.Output)
}
