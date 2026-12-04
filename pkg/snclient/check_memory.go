package snclient

import (
	"context"
	"fmt"
	"regexp"
	"runtime"

	"github.com/consol-monitoring/snclient/pkg/humanize"
	"github.com/shirou/gopsutil/v4/mem"
)

func init() {
	AvailableChecks["check_memory"] = CheckEntry{"check_memory", NewCheckMemory}
}

type CheckMemory struct {
	memType CommaStringList
	// List the top N cpu consuming processes
	numProcs int64
	// Show arguments when listing the top N processes
	showArgs bool
	useFree  bool
}

func NewCheckMemory() CheckHandler {
	var memType CommaStringList
	switch runtime.GOOS {
	case "windows":
		memType = []string{"physical", "committed"}
	default:
		memType = []string{"physical", "swap"}
	}

	return &CheckMemory{
		memType: memType,
	}
}

func (l *CheckMemory) Build() *CheckData {
	return &CheckData{
		name: "check_memory",
		description: `Checks the memory usage on the host.

You can check these memory types:

- physical: physical memory
- swap: swap memory (pagefile on Windows)
- committed: committed memory as shown in the Windows task manager (Windows only, physical + swap)
- virtual: available Windows virtual address space (Windows only)

Read more about [Windows virtual address space](https://learn.microsoft.com/en-us/windows/win32/api/sysinfoapi/ns-sysinfoapi-memorystatusex).`,
		implemented:  ALL,
		hasInventory: ListInventory,
		result: &CheckResult{
			State: CheckExitOK,
		},
		args: map[string]CheckArgument{
			"type":            {value: &l.memType, description: "Memory types to check. Default: physical,committed (Windows) or physical,swap (other systems)"},
			"use-free":        {value: &l.useFree, description: "Calculate used physical memory as total minus free (instead of available) memory"},
			"n|procs-to-show": {value: &l.numProcs, description: "Number of top resource-consuming processes to show"},
			"show-args":       {value: &l.showArgs, description: "Show arguments for the top N processes"},
		},
		defaultWarning:  "used > 80%",
		defaultCritical: "used > 90%",
		detailSyntax:    "%(type) = %(used)/%(size) (%(used_pct | fmt=%.1f )%)",
		topSyntax:       "%(status) - %(list)",
		attributes: []CheckAttribute{
			{name: "<type>", description: "Used bytes with the type as key", unit: UByte},
			{name: "type", description: "Checked type, either 'physical' or 'committed', 'swap' or 'virtual' (Windows only)"},
			{name: "used", description: "Used memory in human readable bytes (IEC)", unit: UByte},
			{name: "used_bytes", description: "Used memory in bytes (IEC)", unit: UByte},
			{name: "used_pct", description: "Used memory in percent", unit: UPercent},
			{name: "free", description: "Free memory in human readable bytes (IEC)", unit: UByte},
			{name: "free_bytes", description: "Free memory in bytes (IEC)", unit: UByte},
			{name: "free_pct", description: "Free memory in percent", unit: UPercent},
			{name: "size", description: "Total memory in human readable bytes (IEC)", unit: UByte},
			{name: "size_bytes", description: "Total memory in bytes (IEC)", unit: UByte},
			{name: "caches", description: "Memory used by the page cache in human readable bytes (IEC, physical type only)", unit: UByte},
			{name: "caches_bytes", description: "Memory used by the page cache in bytes (IEC, physical type only)", unit: UByte},
			{name: "caches_pct", description: "Memory used by the page cache in percent (physical type only)", unit: UPercent},
		},
		extraFilterAttributes: []*regexp.Regexp{
			regexp.MustCompile(`^(?i)physical$`),
			regexp.MustCompile(`^(?i)swap$`),
			regexp.MustCompile(`^(?i)committed$`),
			regexp.MustCompile(`^(?i)virtual$`),
		},
		exampleDefault: `
    check_memory
    OK - physical = 6.98 GiB, committed = 719.32 MiB|...

Change the output template to show more information:

    check_memory 'top-syntax=%(list)' 'detail-syntax=%(type) free: %(free) used: %(used) size: %(size)'
    physical free: 35.00 B used: 7.01 GiB size: 31.09 GiB, committed free: 27.00 B used: 705.57 MiB size: 977.00 MiB |...

Subtract free memory from total memory. Report the four counters in decimal KB:

    check_memory type=physical --use-free \
        'detail-syntax=%(used_pct | fmt=%.1f)% (%(used)) used.' \
        "perf-config=size_bytes(unit:KB;magic:0.001;suffix:TOTAL) used_bytes(unit:KB;magic:0.001;suffix:USED) \
        free_bytes(unit:KB;magic:0.001;suffix:FREE) caches_bytes(unit:KB;magic:0.001;suffix:CACHES) *(ignore:yes)"
	`,
		exampleArgs: `'warn=used > 80%' 'crit=used > 90%'`,
	}
}

func (l *CheckMemory) Check(ctx context.Context, _ *Agent, check *CheckData, _ []Argument) (*CheckResult, error) {
	check.SetDefaultThresholdUnit("%", []string{"used", "free", "caches"})

	physical, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching virtual memory failed: %w", err)
	}

	if physical.Total == 0 {
		return nil, fmt.Errorf("total physical memory is zero")
	}

	if l.numProcs > 0 {
		err = appendProcs(ctx, check, l.numProcs, l.showArgs, "mem")
		if err != nil {
			return nil, fmt.Errorf("procs: %s", err.Error())
		}
	}

	for _, memType := range l.memType {
		switch memType {
		case "physical":
			used := physical.Used
			if l.useFree {
				used = physical.Total - physical.Free
			}
			l.addMemType(check, "physical", used, physical.Free, physical.Total, physical.Cached)
		case "swap":
			swap, err := mem.SwapMemoryWithContext(ctx)
			if err != nil {
				return nil, fmt.Errorf("fetching swap failed: %w", err)
			}
			// macOS changes swap total on demand, so always return something in inventory mode
			if swap.Total > 0 || check.hasArgsSupplied["type"] || (runtime.GOOS == "darwin" && check.output == OutputInventory) {
				l.addMemType(check, "swap", swap.Used, swap.Free, swap.Total)
			}
		case "committed":
			total, avail, err := l.committedMemory()
			if err != nil {
				return nil, err
			}
			if total > 0 || check.hasArgsSupplied["type"] {
				l.addMemType(check, "committed", total-avail, avail, total)
			}
		case "virtual":
			if runtime.GOOS != "windows" {
				return nil, fmt.Errorf("virtual memory is only supported on windows")
			}
			virtTotal, virtAvail, err := l.virtualMemory()
			if err != nil {
				return nil, err
			}
			l.addMemType(check, "virtual", virtTotal-virtAvail, virtAvail, virtTotal)
		default:
			return nil, fmt.Errorf("unknown type, please use 'physical',  'committed', 'swap' or 'virtual'")
		}
	}

	return check.Finalize()
}

func (l *CheckMemory) addMemType(check *CheckData, name string, used, free, total uint64, caches ...uint64) {
	entry := map[string]string{
		name:         fmt.Sprintf("%d", used),
		"type":       name,
		"used":       humanize.IBytesF(used, 2),
		"used_bytes": fmt.Sprintf("%d", used),
		"used_pct":   fmt.Sprintf("%.3f", (float64(used) * 100 / float64(total))),
		"free":       humanize.IBytesF(free, 2),
		"free_bytes": fmt.Sprintf("%d", free),
		"free_pct":   fmt.Sprintf("%.3f", (float64(free) * 100 / float64(total))),
		"size":       humanize.IBytesF(total, 2),
		"size_bytes": fmt.Sprintf("%d", total),
	}
	if len(caches) > 0 {
		entry["caches"] = humanize.IBytesF(caches[0], 2)
		entry["caches_bytes"] = fmt.Sprintf("%d", caches[0])
		// avoid NaN values in percentages when total is zero
		if total == 0 {
			entry["caches_pct"] = "0"
		} else {
			entry["caches_pct"] = fmt.Sprintf("%.3f", (float64(caches[0]) * 100 / float64(total)))
		}
	}
	// avoid NaN values in percentages when total is zero
	if total == 0 {
		entry["used_pct"] = "0"
		entry["free_pct"] = "0"
	}
	check.listData = append(check.listData, entry)
	if check.HasMetric("free") || check.HasMetric("free_pct") {
		check.warnThreshold = check.TransformMultipleKeywords([]string{"free_pct"}, "free", check.warnThreshold)
		check.critThreshold = check.TransformMultipleKeywords([]string{"free_pct"}, "free", check.critThreshold)
		check.AddBytePercentMetrics("free", name, "_free", float64(free), float64(total), entry)
	}
	if check.HasMetric("used") || check.HasMetric("used_pct") {
		check.warnThreshold = check.TransformMultipleKeywords([]string{"used_pct"}, "used", check.warnThreshold)
		check.critThreshold = check.TransformMultipleKeywords([]string{"used_pct"}, "used", check.critThreshold)
		check.AddBytePercentMetrics("used", name, "", float64(used), float64(total), entry)
	}
	if len(caches) > 0 && (check.HasMetric("caches") || check.HasMetric("caches_pct")) {
		check.warnThreshold = check.TransformMultipleKeywords([]string{"caches_pct"}, "caches", check.warnThreshold)
		check.critThreshold = check.TransformMultipleKeywords([]string{"caches_pct"}, "caches", check.critThreshold)
		check.AddBytePercentMetrics("caches", name, "_caches", float64(caches[0]), float64(total), entry)
	}
}
