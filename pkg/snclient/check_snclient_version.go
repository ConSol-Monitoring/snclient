package snclient

import (
	"context"
	"runtime"
	"time"

	"github.com/consol-monitoring/snclient/pkg/convert"
)

func init() {
	AvailableChecks["check_snclient_version"] = CheckEntry{"check_snclient_version", NewCheckSNClientVersion}
	AvailableChecks["check_nscp_version"] = AvailableChecks["check_snclient_version"]
}

type CheckSNClientVersion struct{}

func NewCheckSNClientVersion() CheckHandler {
	return &CheckSNClientVersion{}
}

func (l *CheckSNClientVersion) Build() *CheckData {
	return &CheckData{
		name:        "check_snclient_version",
		description: "Check and return SNClient version.",
		implemented: ALL,
		result: &CheckResult{
			State: CheckExitOK,
		},
		detailSyntax: "%(name) %(version) (Build: %(build), %(go))",
		topSyntax:    "%(list)",
		attributes: []CheckAttribute{
			{name: "name", description: "The name of this agent"},
			{name: "version", description: "Version string"},
			{name: "build", description: "Git commit ID of this build"},
			{name: "go", description: "Go version this build was made with"},
			{name: "config_date", description: "Time of the last config load (RFC 3339, UTC)"},
			{name: "config_hash", description: "SHA-256 of the redacted effective config"},
		},
		exampleDefault: `
    check_snclient_version
    SNClient v0.12.0036 (Build: 5e351bb, go1.21.6)

There is an alias 'check_nscp_version' for this command.
	`,
	}
}

func (l *CheckSNClientVersion) Check(_ context.Context, snc *Agent, check *CheckData, _ []Argument) (*CheckResult, error) {
	// the list is also used by check_snclient, keep a stable detail syntax
	detailSyntax := "%(name) %(version) (Build: %(build), %(go)"
	entry := map[string]string{
		"name":    NAME,
		"version": snc.Version(),
		"build":   Build,
		"go":      runtime.Version(),
	}
	if rs := snc.runSet; rs != nil && !rs.configDate.IsZero() {
		detailSyntax += ", Config Date: %(config_date), Config Hash: %(config_hash)"
		entry["config_date"] = snc.runSet.configDate.Format(time.RFC3339)
		entry["config_hash"] = snc.runSet.ConfigHash()
	}
	detailSyntax += ")"
	check.detailSyntax = detailSyntax
	check.listData = append(check.listData, entry)

	v := convert.VersionF64(snc.Version())
	if v > 0 {
		check.result.Metrics = append(check.result.Metrics, &CheckMetric{
			Name:     "version",
			Value:    v,
			Warning:  check.warnThreshold,
			Critical: check.critThreshold,
		})
	}

	return check.Finalize()
}
