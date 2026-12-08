//go:build windows || linux

package snclient

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/consol-monitoring/snclient/pkg/convert"
	"github.com/shirou/gopsutil/v4/process"
)

func (l *CheckService) addProcMetrics(ctx context.Context, pidStr string, listEntry map[string]string) error {
	if pidStr == "" {
		return nil
	}
	cpuTotal := float64(0)
	rss := uint64(0)
	vms := uint64(0)
	createTimeUnix := int64(0)
	for pidStrEx := range strings.SplitSeq(pidStr, ",") {
		pid, err := convert.Int32E(pidStrEx)
		if err != nil {
			return fmt.Errorf("pid is not a number: %s: %s", pidStrEx, err.Error())
		}
		if pid <= 0 {
			return fmt.Errorf("pid is not a positive number: %s", pidStrEx)
		}

		proc, err := process.NewProcess(pid)
		if err != nil {
			log.Tracef("%s", fmt.Errorf("pid not found %d: %s", pid, err.Error()).Error())

			return nil
		}

		createTimeMillis, err := proc.CreateTimeWithContext(ctx)
		if err == nil {
			ctMillis := createTimeMillis / 1e3
			if createTimeUnix == 0 || ctMillis < createTimeUnix {
				createTimeUnix = ctMillis
			}
		}

		cpuTotal += l.procCPUPercent(ctx, proc, createTimeMillis)

		mem, _ := proc.MemoryInfoWithContext(ctx)
		if mem != nil {
			rss += mem.RSS
			vms += mem.VMS
		}
	}

	listEntry["cpu"] = fmt.Sprintf("%f", cpuTotal)
	listEntry["rss"] = fmt.Sprintf("%d", rss)
	listEntry["vms"] = fmt.Sprintf("%d", vms)
	if createTimeUnix > 0 {
		listEntry["created"] = fmt.Sprintf("%d", createTimeUnix)
		listEntry["age"] = fmt.Sprintf("%d", time.Now().Unix()-createTimeUnix)
	}

	return nil
}

// procCpuPercent returns the CPU usage of a process in percent since the last
// sample at least one minute old, falling back to the lifetime average.
func (l *CheckService) procCPUPercent(ctx context.Context, proc *process.Process, createTimeMillis int64) float64 {
	cpuT, err := proc.TimesWithContext(ctx)
	if err != nil {
		cpuP, err := proc.CPUPercentWithContext(ctx)
		if err != nil {
			return 0
		}

		return cpuP
	}
	cpuSeconds := cpuTimesTotal(cpuT)
	cpuP, ok := l.snc.cpuUsageSince(proc.Pid, createTimeMillis, cpuSeconds, time.Now())
	if ok || createTimeMillis == 0 {
		return cpuP
	}

	age := time.Since(time.UnixMilli(createTimeMillis)).Seconds()
	if age <= 0 {
		return 0
	}

	return 100 * cpuSeconds / age
}

func (l *CheckService) addServiceMetrics(service string, serviceState float64, check *CheckData, listEntry map[string]string) { //nolint:funlen //makes no sense splitting
	if check.HasMetric("state") {
		check.result.Metrics = append(
			check.result.Metrics,
			&CheckMetric{
				Name:  service,
				Value: serviceState,
			},
		)
	}

	rssNeeded := check.HasMetric("rss") || check.showAll || len(l.services) > 0
	vmsNeeded := check.HasMetric("vms") || check.showAll || len(l.services) > 0
	cpuNeeded := check.HasMetric("cpu") || check.showAll || len(l.services) > 0
	tasksNeeded := check.HasMetric("tasks") || check.showAll || len(l.services) > 0

	if rssNeeded || vmsNeeded {
		if _, ok := listEntry["rss"]; ok {
			check.result.Metrics = append(
				check.result.Metrics,
				&CheckMetric{
					ThresholdName: "rss",
					Name:          service,
					Suffix:        " rss",
					Value:         convert.Int64(listEntry["rss"]),
					Unit:          "B",
					Warning:       check.warnThreshold,
					Critical:      check.critThreshold,
					Min:           &Zero,
				},
				&CheckMetric{
					ThresholdName: "vms",
					Name:          service,
					Suffix:        " vms",
					Value:         convert.Int64(listEntry["vms"]),
					Unit:          "B",
					Warning:       check.warnThreshold,
					Critical:      check.critThreshold,
					Min:           &Zero,
				},
			)
		} else {
			check.result.Metrics = append(
				check.result.Metrics,
				&CheckMetric{
					Name:   service,
					Suffix: " rss",
					Value:  "U",
				},
				&CheckMetric{
					Name:   service,
					Suffix: " vms",
					Value:  "U",
				},
			)
		}
	}

	if cpuNeeded {
		if _, ok := listEntry["cpu"]; ok {
			check.result.Metrics = append(
				check.result.Metrics,
				&CheckMetric{
					ThresholdName: "cpu",
					Name:          service,
					Suffix:        " cpu",
					Value:         convert.Float64(listEntry["cpu"]),
					Unit:          "%",
					Warning:       check.warnThreshold,
					Critical:      check.critThreshold,
					Min:           &Zero,
				},
			)
		} else {
			check.result.Metrics = append(
				check.result.Metrics,
				&CheckMetric{
					Name:   service,
					Suffix: " cpu",
					Value:  "U",
				},
			)
		}
	}

	if _, ok := listEntry["tasks"]; ok && tasksNeeded {
		check.result.Metrics = append(
			check.result.Metrics,
			&CheckMetric{
				ThresholdName: "tasks",
				Name:          service,
				Suffix:        " tasks",
				Value:         convert.Int64(listEntry["tasks"]),
				Unit:          "",
				Warning:       check.warnThreshold,
				Critical:      check.critThreshold,
				Min:           &Zero,
			},
		)
	}
}

// matchesServiceExclude reports whether a value matches a case-insensitive exclusion pattern, including wildcards.
func matchesServiceExclude(excludes []string, value string) bool {
	value = strings.ToLower(value)
	if slices.Contains(excludes, value) {
		return true
	}

	return slices.ContainsFunc(excludes, func(pattern string) bool {
		match, err := path.Match(strings.ToLower(pattern), value)

		return err == nil && match
	})
}

func (l *CheckService) isRequired(check *CheckData, entry map[string]string, services, excludes []string) bool {
	name := strings.ToLower(entry["name"])
	desc := strings.ToLower(entry["desc"])
	if matchesServiceExclude(excludes, name) || matchesServiceExclude(excludes, desc) {
		log.Tracef("service %s excluded by exclude list", name)

		return false
	}
	if slices.Contains(services, "*") {
		return true
	}

	foundByName := slices.ContainsFunc(services, func(e string) bool { return strings.EqualFold(e, name) })
	foundByDesc := slices.ContainsFunc(services, func(e string) bool { return strings.EqualFold(e, desc) })

	if len(services) > 0 && !foundByName && !foundByDesc {
		log.Tracef("service %s excluded by not matching service list", name)

		return false
	}

	if !check.MatchMapCondition(check.filter, entry, true) {
		log.Tracef("service %s excluded by filter", name)

		return false
	}

	return true
}
