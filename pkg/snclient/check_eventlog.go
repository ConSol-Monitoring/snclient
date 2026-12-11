package snclient

func init() {
	AvailableChecks["check_eventlog"] = CheckEntry{"check_eventlog", NewCheckEventlog}
}

const DefaultUniqueIndex = "%(log)-%(source)-%(id)"

type CheckEventlog struct {
	files             []string
	scanRange         string
	truncateMessage   int
	uniqueIndex       string
	eventCodesFilters []string
}

func NewCheckEventlog() CheckHandler {
	return &CheckEventlog{
		scanRange:   "-24h",
		uniqueIndex: "1",
	}
}

func (l *CheckEventlog) Build() *CheckData {
	return &CheckData{
		name: "check_eventlog",
		description: `Checks Windows event log entries.

This check reads all installed event log channels with the Windows Event Log API
(wevtapi.dll). Without file or log, it reads Application and System. Use file=all
to read every channel.

The check reads events newer than scan-range and applies the filter afterwards.
Errors from explicitly requested channels are returned. Automatically selected
channels are read best effort; if none can be read, the check returns an error.

The log access setting in the [/settings/check/eventlog] section can restrict
which channels the check may read.`,
		implemented: Windows,
		result: &CheckResult{
			State: CheckExitOK,
		},
		hasInventory: NoCallInventory,
		args: map[string]CheckArgument{
			"file":             {value: &l.files, description: "Event log channel to read. Use 'all' alone to read every channel. Repeat this option to check multiple channels."},
			"log":              {value: &l.files, description: "Alias for file"},
			"timezone":         {description: "Set the timezone for time metrics (default is local time)"},
			"scan-range":       {value: &l.scanRange, description: "Time range to search for messages (default is 24h)"},
			"truncate-message": {value: &l.truncateMessage, description: "Maximum length of each event log message"},
			"unique-index":     {value: &l.uniqueIndex, description: "Fields that identify unique events. Set to 0 to disable. Default is \"" + DefaultUniqueIndex + "\""},
			"unique":           {value: &l.uniqueIndex, description: "Alias for unique-index"},
			"event-codes": {value: &l.eventCodesFilters, isFilter: true, description: "Only show events with these event codes. SNClient combines comma-separated values with OR. " +
				"Valid range: 0-65535. You can repeat this option."},
		},
		defaultFilter:   "level in ('warning', 'error', 'critical')",
		defaultWarning:  "level = 'warning' or problem_count > 0",
		defaultCritical: "level in ('error', 'critical')",
		detailSyntax:    "%(file) %(source) (%(message))",
		okSyntax:        "%(status) - Event log seems fine",
		topSyntax:       "%(status) - %(count) message(s) %(problem_list)",
		emptySyntax:     "%(status) - No entries found",
		emptyState:      0,
		attributes: []CheckAttribute{
			{name: "file", description: "The event log channel name"},
			{name: "log", description: "Alias for file"},
			{name: "computer", description: "Which computer generated the message (Computer)"},
			{name: "id", description: "Event ID"},
			{name: "eventidentifier", description: "Event identifier (EventID)"},
			{name: "level", description: "Severity level (error, warning, information, verbose)"},
			{name: "message", description: "The message as a string"},
			{name: "source", description: "The event provider name"},
			{name: "provider", description: "Alias for source"},
			{name: "written", description: "Time of the message being written (TimeCreated)", unit: UDate},
		},
		exampleDefault: `
    check_eventlog
    OK - Event log seems fine

    Return all events. By default, the check returns only unique events:

    check_eventlog "detail-syntax=%(id) %(uniqueindex)" "unique-index=0"
    WARNING - 4 message(s) warning(10010 Application-Microsoft-Windows-RestartManager-10010, 10016 System-Microsoft-Windows-DistributedCOM-10016, 6155 System-LsaSrv-6155, 6147 System-LsaSrv-6147)
	`,
		exampleArgs: `filter=provider = 'Microsoft-Windows-Security-SPP' and id = 903 and message like 'foo'`,
	}
}
