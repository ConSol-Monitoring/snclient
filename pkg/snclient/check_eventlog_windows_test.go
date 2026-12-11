package snclient

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestCheckEventlog(t *testing.T) {
	snc := Agent{}
	// match nothing
	res := snc.RunCheck("check_eventlog", []string{"file=System", "filter=id < 0", "scan-range=-1h"})
	assert.Equalf(t, CheckExitOK, res.State, "state OK")
	assert.Regexpf(
		t,
		`^OK - No entries found`,
		string(res.BuildPluginOutput()),
		"output matches",
	)

	// match nothing by id and source
	res = snc.RunCheck("check_eventlog", []string{
		"file=System",
		"filter=id in (65535) and source like 'snclient-no-such-source'",
		"scan-range=-1h",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK")
	assert.Regexpf(
		t,
		`^OK - No entries found`,
		string(res.BuildPluginOutput()),
		"output matches",
	)
}

func TestCheckEventlogAccess(t *testing.T) {
	snc := StartTestAgent(t, `
[/settings/check/eventlog]
log access = allowed
allowed logs = Application
allowed logs += System
`)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_eventlog", []string{"file=System", "filter=id < 0", "scan-range=-1h"})
	assert.Equalf(t, CheckExitOK, res.State, "state OK")
	assert.Regexpf(t, `^OK - No entries found`, string(res.BuildPluginOutput()), "output matches")

	res = snc.RunCheck("check_eventlog", []string{"file=Security", "filter=id < 0", "scan-range=-1h"})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN")
	assert.Contains(t, string(res.BuildPluginOutput()), "not allowed")

	res = snc.RunCheck("check_eventlog", []string{"filter=id < 0", "scan-range=-1h"})
	assert.Equalf(t, CheckExitOK, res.State, "state OK")

	res = snc.RunCheck("check_eventlog", []string{"file=all", "filter=id < 0", "scan-range=-1h"})
	assert.Equalf(t, CheckExitOK, res.State, "state OK")
}

func TestCheckEventlogAllMixed(t *testing.T) {
	snc := Agent{}
	res := snc.RunCheck("check_eventlog", []string{"file=all", "file=System", "scan-range=-1h"})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN")
	assert.Contains(t, string(res.BuildPluginOutput()), "cannot be combined")
}

func TestCheckEventlogAccessWildcard(t *testing.T) {
	snc := StartTestAgent(t, `
[/settings/check/eventlog]
log access = allowed
allowed logs = Appl*
`)
	defer StopTestAgent(t, snc)

	res := snc.RunCheck("check_eventlog", []string{
		"file=Application",
		"filter=id < 0",
		"scan-range=-1h",
	})
	assert.Equalf(t, CheckExitOK, res.State, "state OK")
}

func TestEventlogAccessPolicyWildcard(t *testing.T) {
	cfg := NewConfig(false)
	require.NoError(t, cfg.ParseINI(`
[/settings/check/eventlog]
log access = allowed
allowed logs = Microsoft-Windows-*
`, "test.ini", nil))

	policy, err := newEventLogAccessPolicy(&Agent{config: cfg})
	require.NoError(t, err)
	assert.True(t, policy.allows("Microsoft-Windows-Fault-Tolerant-Heap/Operational"))
	assert.False(t, policy.allows("Application"))
}

func TestEventlogAccessPolicySubchannel(t *testing.T) {
	policy := &eventLogAccessPolicy{
		rules: []eventLogAccessRule{{channel: "Microsoft-Windows-Fault-Tolerant-Heap"}},
	}
	assert.True(t, policy.allows("Microsoft-Windows-Fault-Tolerant-Heap/Operational"))
	assert.False(t, policy.allows("Microsoft-Windows-Fault-Tolerant-HeapOther/Operational"))
}

func TestEventlogMessageFilterBeforeUnique(t *testing.T) {
	cond, err := NewCondition("message = 'second'", nil)
	require.NoError(t, err)
	check := &CheckData{filter: ConditionList{cond}}
	eventlog := &CheckEventlog{uniqueIndex: "%(id)"}
	uniqueIndexList := map[string]map[string]string{}

	first := &eventLogEvent{Channel: "Application", Provider: "test", EventCode: 1, EventIdentifier: 1, Message: "first"}
	second := &eventLogEvent{Channel: "Application", Provider: "test", EventCode: 1, EventIdentifier: 1, Message: "second"}

	eventlog.addEventLogEvent(check, first, true, true, uniqueIndexList)
	eventlog.addEventLogEvent(check, second, true, true, uniqueIndexList)

	require.Len(t, check.listData, 1)
	assert.Equal(t, "second", check.listData[0]["message"])
	assert.Equal(t, "1", check.listData[0]["_count"])
}

func TestCheckEventlogRenderError(t *testing.T) {
	oldRender := eventLogRenderEvent
	defer func() { eventLogRenderEvent = oldRender }()
	eventLogRenderEvent = func(_, _ windows.Handle, _ string) (eventLogEvent, error) {
		return eventLogEvent{}, errors.New("render failed")
	}

	snc := Agent{}
	res := snc.RunCheck("check_eventlog", []string{"file=System", "filter=none", "scan-range=-7d"})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN")
	assert.Contains(t, string(res.BuildPluginOutput()), "render failed")
}

func TestEventlogCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := getEventLog(ctx, "System", time.Now().Add(-time.Hour), nil, "", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context canceled")
}

func TestCheckEventlogUnknownChannel(t *testing.T) {
	snc := Agent{}
	res := snc.RunCheck("check_eventlog", []string{"file=snclient-no-such-channel"})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN")
	assert.Contains(t, string(res.BuildPluginOutput()), "snclient-no-such-channel")

	// A successful channel must not hide the error of an explicitly requested channel.
	res = snc.RunCheck("check_eventlog", []string{
		"file=System",
		"file=snclient-no-such-channel",
		"filter=id < 0",
		"scan-range=-1h",
	})
	assert.Equalf(t, CheckExitUnknown, res.State, "state UNKNOWN")
	assert.Contains(t, string(res.BuildPluginOutput()), "snclient-no-such-channel")
}

func TestCheckEventlogEventCodes(t *testing.T) {
	tests := []struct {
		test    string
		filters []string
		groups  [][]uint64
		errMsg  string
	}{
		{test: "no filters", filters: nil, groups: [][]uint64{}},
		{test: "single event code", filters: []string{"100"}, groups: [][]uint64{{100}}},
		{
			test:    "event codes with spaces",
			filters: []string{" 100 , 101 ,"},
			groups:  [][]uint64{{100, 101}},
		},
		{test: "event codes max value", filters: []string{"65535"}, groups: [][]uint64{{65535}}},
		{
			test:    "multiple event code filters",
			filters: []string{"100,101", "102"},
			groups:  [][]uint64{{100, 101}, {102}},
		},
		{
			test:    "event codes out of range",
			filters: []string{"65536"},
			errMsg:  "invalid event code \"65536\": must be an integer between 0 and 65535",
		},
		{
			test:    "negative event codes",
			filters: []string{"-1"},
			errMsg:  "invalid event code \"-1\"",
		},
		{
			test:    "event codes empty",
			filters: []string{" , "},
			errMsg:  "no event codes specified",
		},
	}

	for _, test := range tests {
		t.Run(test.test, func(t *testing.T) {
			check := &CheckEventlog{eventCodesFilters: test.filters}
			groups, err := check.parseEventCodes()
			if test.errMsg != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), test.errMsg)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.groups, groups)
		})
	}
}

func TestCheckEventlogMatchesEventCodes(t *testing.T) {
	assert.True(t, matchesEventCodes(100, [][]uint64{{100, 101}}))
	assert.False(t, matchesEventCodes(102, [][]uint64{{100, 101}}))
	assert.False(t, matchesEventCodes(102, [][]uint64{{100, 101}, {102}}))
	assert.True(t, matchesEventCodes(102, [][]uint64{{100, 101, 102}, {102}}))
	assert.False(t, matchesEventCodes(100, [][]uint64{{100, 101}, {102}}))
	assert.True(t, matchesEventCodes(100, nil))
}

func TestEventlogBuildEventCodeXPath(t *testing.T) {
	assert.Empty(t, buildEventCodeXPath(nil))
	assert.Equal(t, "EventID=1002", buildEventCodeXPath([][]uint64{{1002}}))
	assert.Equal(t, "EventID=1 or EventID=2", buildEventCodeXPath([][]uint64{{1, 2}}))
	assert.Equal(t, "EventID=1 and EventID=2", buildEventCodeXPath([][]uint64{{1}, {2}}))
	assert.Equal(t, "(EventID=1 or EventID=2) and (EventID=2 or EventID=3)",
		buildEventCodeXPath([][]uint64{{1, 2}, {2, 3}}))
	atLimit := make([]uint64, maxEventCodeQueryValues)
	for i := range atLimit {
		atLimit[i] = uint64(i)
	}
	assert.NotEmpty(t, buildEventCodeXPath([][]uint64{atLimit}))
	tooMany := make([]uint64, maxEventCodeQueryValues+1)
	assert.Empty(t, buildEventCodeXPath([][]uint64{tooMany}))
	half := maxEventCodeQueryValues / 2
	assert.NotEmpty(t, buildEventCodeXPath([][]uint64{make([]uint64, half), make([]uint64, half)}))
	assert.Empty(t, buildEventCodeXPath([][]uint64{make([]uint64, half), make([]uint64, half+1)}))
}

func TestEventlogGetChannels(t *testing.T) {
	channels, err := getEventLogChannels(context.Background())
	require.NoError(t, err)
	assert.Contains(t, channels, "Application")
	assert.Contains(t, channels, "System")
}

func TestEventlogGetLog(t *testing.T) {
	events, err := getEventLog(context.Background(), "System", time.Now().Add(-7*24*time.Hour), nil, "", false)
	require.NoError(t, err)
	require.NotEmpty(t, events)

	for _, event := range events {
		assert.Equal(t, "System", event.Channel)
		assert.NotEmpty(t, event.Provider)
		assert.NotZero(t, event.TimeWritten)
		assert.NotZero(t, event.EventIdentifier)
	}
}

func TestEventlogGetLogUnknownChannel(t *testing.T) {
	_, err := getEventLog(context.Background(), "snclient-no-such-channel", time.Now().Add(-time.Hour), nil, "", false)
	require.Error(t, err)
}

func TestEventlogEventType(t *testing.T) {
	assert.Equal(t, "audit failure", eventLogType(0, keywordAuditFailure))
	assert.Equal(t, "audit success", eventLogType(0, keywordAuditSuccess))
	assert.Equal(t, "error", eventLogType(1, 0))
	assert.Equal(t, "error", eventLogType(2, 0))
	assert.Equal(t, "warning", eventLogType(3, 0))
	assert.Equal(t, "information", eventLogType(4, 0))
	assert.Equal(t, "verbose", eventLogType(5, 0))
	assert.Equal(t, "information", eventLogType(0, 0))
}

func TestEvtVariantSize(t *testing.T) {
	assert.Equal(t, uintptr(16), unsafe.Sizeof(evtVariant{}))
}

func TestEvtVariantUint64Value(t *testing.T) {
	tests := []struct {
		name  string
		value uint64
		typ   uint32
		want  uint64
	}{
		{name: "byte", value: math.MaxUint8 | 1<<8, typ: evtVarTypeByte, want: math.MaxUint8},
		{name: "uint16", value: math.MaxUint16 | 1<<16, typ: evtVarTypeUInt16, want: math.MaxUint16},
		{name: "uint32", value: math.MaxUint32 | 1<<32, typ: evtVarTypeUInt32, want: math.MaxUint32},
		{name: "uint64", value: math.MaxUint64, typ: evtVarTypeUInt64, want: math.MaxUint64},
		{name: "hex int32", value: math.MaxUint32 | 1<<32, typ: evtVarTypeHexInt32, want: math.MaxUint32},
		{name: "hex int64", value: math.MaxUint64, typ: evtVarTypeHexInt64, want: math.MaxUint64},
		{name: "null", value: math.MaxUint64, typ: evtVarTypeNull, want: 0},
		{name: "wrong type", value: math.MaxUint64, typ: evtVarTypeString, want: 0},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			variant := evtVariant{Value: test.value, Type: test.typ}
			assert.Equal(t, test.want, variant.uint64Value())
		})
	}
}

func TestEvtVariantStringValue(t *testing.T) {
	ptr := windows.StringToUTF16Ptr("snclient")
	variant := evtVariant{Type: evtVarTypeString}
	*(*unsafe.Pointer)(unsafe.Pointer(&variant.Value)) = unsafe.Pointer(ptr)

	assert.Equal(t, "snclient", variant.stringValue())
	assert.Empty(t, (&evtVariant{Type: evtVarTypeByte, Value: 1}).stringValue())
}

func TestEvtVariantTimeValue(t *testing.T) {
	want := time.Now().UTC().Truncate(time.Microsecond)
	filetime := windows.NsecToFiletime(want.UnixNano())
	variant := evtVariant{
		Value: uint64(filetime.HighDateTime)<<32 | uint64(filetime.LowDateTime),
		Type:  evtVarTypeFileTime,
	}

	assert.True(t, want.Equal(variant.timeValue()))
	assert.True(t, (&evtVariant{Type: evtVarTypeByte}).timeValue().IsZero())
}
