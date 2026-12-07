package snclient

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	_ "net/http/pprof" //nolint:gosec // default muxer is not exposed by default
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/consol-monitoring/snclient/pkg/counter"
	"github.com/consol-monitoring/snclient/pkg/humanize"
	"github.com/consol-monitoring/snclient/pkg/utils"
	"github.com/consol-monitoring/snclient/pkg/wmi"
	"github.com/kdar/factorlog"
	deadlock "github.com/sasha-s/go-deadlock"
	daemon "github.com/sevlyar/go-daemon"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/process"
)

const (
	// NAME contains the snclient full official name.
	NAME = "SNClient"

	DESCRIPTION = "SNClient (Secure Naemon Client) is a general purpose" +
		" monitoring agent designed as replacement for NRPE and NSClient++."

	// VERSION contains the actual snclient version.
	VERSION = "1.02"

	// ExitCodeOK is used for normal exits.
	ExitCodeOK = 0

	// ExitCodeError is used for erroneous exits.
	ExitCodeError = 2

	// ExitCodeUnknown is used for unknown exits.
	ExitCodeUnknown = 3

	// BlockProfileRateInterval sets the profiling interval when started with -profile.
	BlockProfileRateInterval = 10

	// DefaultSocketTimeout sets the default timeout for tcp sockets.
	DefaultSocketTimeout = 60 * time.Second

	// DefaultCmdTimeout sets the default timeout for running commands.
	DefaultCmdTimeout = 30 * time.Second

	// DefaultProfilerTimeout sets the default timeout for pprof handler.
	DefaultProfilerTimeout = 180 * time.Second

	// DefaultGCPercentage sets gc level like GOGC environment.
	DefaultGCPercentage = 30

	// DefaultCacheFolderPermissions sets permissions for cache folder
	DefaultCacheFolderPermissions = 0o750
)

var (
	// Build contains the current git commit id
	// compile passing -ldflags "-X snclient.Build <build sha1>" to set the id.
	Build = ""

	// Revision contains the minor version number (number of commits, since last tag)
	// compile passing -ldflags "-X snclient.Revision <commits>" to set the revision number.
	Revision = ""

	// Branch contains the git branch name.
	// compile passing -ldflags "-X snclient.Branch <branch>" to set the branch name.
	Branch = ""

	// procCmdLineNamePrefixColonRe matches process cmdlines like:
	// "sshd: /usr/sbin/sshd -D [listener] 0 of 10-100 startups"
	// It intentionally requires whitespace after ":" to avoid false positives like "C:\path" or "http://...".
	procCmdLineNamePrefixColonRe = regexp.MustCompile(`^([^:\s]+):\s+`)

	// can be used by tests for bypass capabilities check
	testModeFakeHasCapabilities = false
)

// MainStateType is used to set different states of the main loop.
type MainStateType int

const (
	// Reload flag if used after a sighup.
	Reload MainStateType = iota

	// Shutdown is used when sigint received.
	Shutdown

	// ShutdownGraceFully is used when sigterm received.
	ShutdownGraceFully

	// Resume is used when signal does not change main state.
	Resume
)

// MainRunMode gives hints about whether snclient runs as server or not.
type MainRunMode int

const (
	_ MainRunMode = iota

	// ModeServer is used for long running modes
	ModeServer

	// ModeOneShot is used for single run commands
	ModeOneShot
)

// InitMode gives hints about whether this is the initial config request or a reload.
type InitMode int

const (
	_ InitMode = iota

	// Initial is used for the initial config request.
	InitInitial

	// Reload is used for a reload request.
	InitReload
)

var (
	AvailableTasks     []*LoadableModule
	AvailableListeners []*LoadableModule

	GlobalMacros = getGlobalMacros()
)

// RunState is used to set different states of the main loop.
type RunState int32

const (
	// Stopped is used for when the mainloop is stopped
	Stopped RunState = iota

	// Pending is used for when the mainloop is starting right now
	Pending

	// Started is used for when the mainloop is running
	Started
)

// https://github.com/golang/go/issues/8005#issuecomment-190753527
type noCopy struct{}

func (*noCopy) Lock()   {}
func (*noCopy) Unlock() {}

type AgentFlags struct {
	ConfigFiles         []string
	Verbose             int
	Quiet               bool
	Help                bool
	Version             bool
	Mode                MainRunMode
	SkipBackgroundTasks bool
	LogLevel            string
	LogFormat           string
	LogFile             string
	Pidfile             string
	ProfilePort         string
	ProfileCPU          string
	ProfileMem          string
	DeadlockTimeout     int
}

type Agent struct {
	config                *Config      // reference to global config object
	Listeners             *ModuleSet   // Listeners stores if we started listeners
	Tasks                 *ModuleSet   // Tasks stores if we started task runners
	Counter               *counter.Set // Counter stores collected counters from tasks
	Flags                 *AgentFlags
	cpuProfileHandler     *os.File
	runSet                *AgentRunSet
	osSignalChannel       chan os.Signal
	running               atomic.Value
	Log                   *factorlog.FactorLog
	profileServer         *http.Server
	invCache              *InvCache
	alreadyParsedLogfiles sync.Map
	procCPU               *cpuSampleStore
}

type ParsedFile struct {
	path   string
	offset int64
	inode  uint64
}

type sortableProc struct {
	cpuPercent float64
	memPercent float32
	proc       *process.Process
}

// AgentRunSet contains the runtime dynamic references
type AgentRunSet struct {
	config     *Config
	listeners  *ModuleSet
	tasks      *ModuleSet
	files      []string
	startTime  time.Time
	cmdAliases map[string]CheckEntry // contains all registered check handler aliases
	cmdWraps   map[string]CheckEntry // contains all registered wrapped check handler
	mode       InitMode

	configDate    time.Time
	effectiveINI  []byte
	configSources []ConfigSource
}

// NewAgent returns a new Agent object ready to be started by Run()
func NewAgent(flags *AgentFlags) *Agent {
	snc := NewAgentSimple(flags)

	// reads the args, check if they are params, if so sends them to the configuration reader
	initSet, err := snc.Init(InitInitial)
	if initSet != nil {
		// create logger early, so start up errors can be added to the default log as well
		snc.createLogger(initSet.config)
		snc.checkConfigProfiler(initSet.config)
	}
	if err != nil {
		LogStderrf("ERROR: %s", err.Error())
		snc.CleanExit(ExitCodeError)
	}
	snc.runSet = initSet
	snc.Tasks = initSet.tasks
	snc.config = initSet.config
	snc.invCache = NewInvCache()

	snc.osSignalChannel = make(chan os.Signal, 1)

	log.Tracef("os args: %#v", os.Args)

	return snc
}

// NewAgentSimple returns a new Agent object and only checks flags
func NewAgentSimple(flags *AgentFlags) *Agent {
	snc := &Agent{
		Listeners: NewModuleSet("listener"),
		Tasks:     NewModuleSet("task"),
		Counter:   counter.NewCounterSet(),
		config:    NewConfig(true),
		Flags:     flags,
		Log:       log,
	}
	snc.running.Store(Stopped)
	snc.checkFlags()
	snc.createLogger(nil)
	snc.invCache = NewInvCache()
	snc.procCPU = newCPUSampleStore()

	return snc
}

// IsRunning returns true if the agent is running
func (snc *Agent) IsRunning() bool {
	val := snc.running.Load()
	if val == nil {
		return false
	}

	return val == Started
}

// Run starts the main loop and blocks until Stop() is called
func (snc *Agent) Run() {
	defer snc.logPanicExit()

	if snc.running.Load() != Stopped {
		log.Panicf("agent is already running")
	}
	snc.running.Store(Pending)
	defer snc.running.Store(Stopped)

	log.Infof("%s", snc.buildStartupMsg())

	snc.createPidFile()
	defer snc.deletePidFile()

	// cleanup inherited child processes when started with syscall.Exec
	reapInheritedChildProcesses()

	signal.Notify(snc.osSignalChannel, syscall.SIGHUP)
	signal.Notify(snc.osSignalChannel, syscall.SIGTERM)
	signal.Notify(snc.osSignalChannel, os.Interrupt)
	signal.Notify(snc.osSignalChannel, syscall.SIGINT)
	setupUsrSignalChannel(snc.osSignalChannel)

	// how many WMI queries may run in parallel
	poolSize, ok, err := snc.config.Section("/settings/wmi").GetInt("worker pool")
	if err != nil || !ok {
		poolSize = min(0, int64(wmi.DefaultPoolSize))
	}

	doOnce.Do(func() {
		if err := wmi.InitWbem(log, int(poolSize)); err != nil {
			LogStderrf("ERROR: wmi initialization failed: %s", err.Error())
			snc.CleanExit(ExitCodeError)
		}
	})

	snc.adjustMemoryAndGCLimits()

	snc.startModules(snc.runSet)
	snc.running.Store(Started)

	for {
		exitState := snc.mainLoop()
		if exitState != Reload {
			// make it possible to call mainLoop() from tests without exiting the tests
			break
		}
	}

	log.Infof("snclient exited (pid:%d)\n", os.Getpid())
}

// RunBackground starts the agent in the background and returns immediately
func (snc *Agent) RunBackground() {
	ctx := &daemon.Context{}

	daemonProc, err := ctx.Reborn()
	if err != nil {
		LogStderrf("ERROR: unable to start daemon mode")

		return
	}

	// parent simply exits
	if daemonProc != nil {
		os.Exit(ExitCodeOK)
	}

	defer func() {
		err := ctx.Release()
		if err != nil {
			LogStderrf("ERROR: %s", err.Error())
		}
	}()

	snc.Run()
}

func (snc *Agent) mainLoop() MainStateType {
	// just wait till someone hits ctrl+c or we have to reload
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			continue
		case sig := <-snc.osSignalChannel:
			exitCode := mainSignalHandler(sig, snc)
			switch exitCode {
			case Resume:
				continue
			case Reload:
				updateSet, err := snc.Init(InitReload)
				if err != nil {
					log.Errorf("reloading configuration failed: %s", err.Error())

					continue
				}

				snc.createLogger(updateSet.config)
				snc.startModules(updateSet)

				return exitCode
			case Shutdown, ShutdownGraceFully:
				snc.stop()

				return exitCode
			}
		}
	}
}

// StartWait calls Run() and waits till the agent is started. Returns true if start was successful
func (snc *Agent) StartWait(maxWait time.Duration) bool {
	go snc.Run()

	waitUntil := time.Now().Add(maxWait)
	for {
		if snc.IsRunning() {
			return true
		}

		if time.Now().After(waitUntil) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Stop sends the shutdown signal
func (snc *Agent) Stop() {
	snc.osSignalChannel <- os.Interrupt
}

// StopWait sends the shutdown signal and waits till the agent is stopped
func (snc *Agent) StopWait(maxWait time.Duration) bool {
	snc.Stop()

	waitUntil := time.Now().Add(maxWait)
	for {
		if !snc.IsRunning() {
			return true
		}

		if time.Now().After(waitUntil) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (snc *Agent) stop() {
	snc.running.Store(Stopped)

	if snc.Tasks != nil {
		snc.Tasks.StopRemove()
	}
	if snc.Listeners != nil {
		snc.Listeners.StopRemove()
	}
}

func (snc *Agent) startModules(initSet *AgentRunSet) {
	if snc.Tasks != initSet.tasks {
		snc.Tasks.StopRemove()
	}
	if snc.Listeners != initSet.listeners {
		snc.Listeners.StopRemove()
	}

	snc.config = initSet.config
	snc.Listeners = initSet.listeners
	snc.Tasks = initSet.tasks

	snc.Tasks.Start(initSet.mode)
	snc.Listeners.Start(initSet.mode)

	snc.runSet = initSet
}

func (snc *Agent) StartTask(name string) error {
	tsk := snc.Tasks.Get(name)
	if tsk == nil {
		return fmt.Errorf("no such task: %s", name)
	}

	err := tsk.Start()
	if err != nil {
		return fmt.Errorf("failed to start task: %s: %w", name, err)
	}

	return nil
}

func (snc *Agent) FindConfigFiles() (files, defaultLocations ConfigFiles) {
	files = ConfigFiles(snc.Flags.ConfigFiles)

	defaultLocations = []string{
		"./snclient.ini",
		"/etc/snclient/snclient.ini",
		filepath.Join(GlobalMacros["exe-path"], "snclient.ini"),
	}

	// no config supplied, check default locations, first match wins
	if len(files) == 0 {
		for _, file := range defaultLocations {
			_, err := os.Stat(file)
			if os.IsNotExist(err) {
				continue
			}
			// check if its readable
			fp, err := os.Open(file)
			if err != nil {
				continue
			}
			fp.Close()
			files = append(files, file)

			break
		}
	}

	return files, defaultLocations
}

func (snc *Agent) Init(mode InitMode) (*AgentRunSet, error) {
	files, defaultLocations := snc.FindConfigFiles()

	// still empty
	if len(files) == 0 && snc.Flags.Mode == ModeServer {
		return nil, fmt.Errorf("no config file supplied (--config=..) and no readable config file found in default locations (%s)",
			strings.Join(defaultLocations, ", "))
	}

	initSet, err := snc.ReadConfiguration(files)
	if err != nil {
		return initSet, err
	}

	initSet.mode = mode

	initSet.tasks = NewModuleSet("tasks")
	err = snc.initModules("tasks", AvailableTasks, initSet, initSet.tasks)
	if err != nil {
		return initSet, fmt.Errorf("task initialization failed: %s", err.Error())
	}

	initSet.listeners = NewModuleSet("listener")
	if snc.Flags.Mode == ModeServer {
		err = snc.initModules("listener", AvailableListeners, initSet, initSet.listeners)
		if err != nil {
			return initSet, fmt.Errorf("listener initialization failed: %s", err.Error())
		}

		if len(initSet.listeners.modules) == 0 {
			log.Warnf("no listener enabled")
		}
	}

	setScriptsRoot(initSet.config)

	return initSet, nil
}

func getGlobalMacros() map[string]string {
	execDir, execFile, execPath, err := utils.GetExecutablePath()
	if err != nil {
		LogStderrf("ERROR: could not detect path to executable: %s", err.Error())
		os.Exit(ExitCodeError)
	}

	hostname, err := os.Hostname()
	if err != nil {
		log.Warnf("failed to get hostname: %s", err.Error())
	}

	fileEXT := ""
	if runtime.GOOS == "windows" {
		fileEXT = ".exe"
	}

	// initialize global macros
	macros := map[string]string{
		"exe-file": execFile,
		"exe-full": execPath,
		"exe-path": execDir,
		"file-ext": fileEXT,
		"goarch":   runtime.GOARCH,
		"goos":     runtime.GOOS,
		"hostname": hostname,
		"pkgarch":  pkgArch(runtime.GOARCH),
	}

	// [paths] macros will be added in config.DefaultMacros()

	return macros
}

func (snc *Agent) ReadConfiguration(files []string) (initSet *AgentRunSet, err error) {
	config := NewConfig(true)
	initSet = &AgentRunSet{
		config:     config,
		files:      files,
		startTime:  time.Now(),
		cmdAliases: make(map[string]CheckEntry),
		cmdWraps:   make(map[string]CheckEntry),
	}
	var parseError error
	for _, path := range files {
		parseError = config.ReadINI(path, snc)
		if parseError != nil {
			break
		}
	}
	if parseError != nil {
		return initSet, fmt.Errorf("reading settings failed: %s", parseError.Error())
	}

	if err = snc.readOpAMPConfig(config); err != nil {
		return initSet, fmt.Errorf("reading opamp config failed: %s", err.Error())
	}

	// apply defaults
	for sectionName, defaults := range DefaultConfig {
		section := config.Section(sectionName)
		section.MergeData(defaults)
	}

	// apply module defaults
	config.ApplyMergeDefaultsAll(moduleConfigDefaults)

	initSet.configDate = time.Now().UTC()
	initSet.effectiveINI = config.EffectiveINI()
	initSet.configSources = config.sources

	// set defaults in path section
	pathSection := snc.setDefaultPaths(config, files)

	// build default macros
	config.DefaultMacros()

	// replace macros in path section early
	for key, val := range pathSection.data {
		val = ReplaceMacros(val, nil, pathSection.data, GlobalMacros)
		pathSection.Set(key, val)
		(*config.defaultMacros)[key] = val
	}

	// shared path must exist
	if err = utils.IsFolder(pathSection.data["shared-path"]); err != nil {
		return initSet, fmt.Errorf("shared-path %s", err.Error())
	}

	// replace other sections
	for _, section := range config.sections {
		err = config.ReplaceMacrosDefault(section, nil)
		if err != nil {
			return initSet, err
		}
	}

	snc.validateTypes(config)

	for key, val := range pathSection.data {
		log.Tracef("conf macro: %s -> %s", key, val)
	}

	return initSet, nil
}

func (snc *Agent) initModules(name string, loadable []*LoadableModule, runSet *AgentRunSet, modules *ModuleSet) error {
	conf := runSet.config

	for _, entry := range loadable {
		// Task initialization can collect metrics. Keep only check registration for run.
		if snc.Flags.SkipBackgroundTasks && name == "tasks" {
			switch entry.ModuleKey {
			case "CheckAlias", "CheckExternalScripts":
			default:
				continue
			}
		}
		enabled, ok, err := entry.IsEnabled(conf)
		switch {
		case err != nil:
			return err
		case !ok:
			log.Tracef("%s %s is disabled by default config. skipping...", name, entry.Name())

			continue
		case !enabled:
			log.Tracef("%s %s is disabled by config. skipping...", name, entry.Name())

			continue
		}

		log.Tracef("init: %s %s", name, entry.Name())
		mod, err := entry.Init(snc, conf, runSet)
		if err != nil {
			return fmt.Errorf("%s: %s", entry.ConfigKey, err.Error())
		}

		name := entry.Name()
		if listener, ok := mod.(RequestHandler); ok {
			name = listener.BindString()
			log.Debugf("bind: %s", name)
		}

		err = modules.Add(name, mod)
		if err != nil {
			return fmt.Errorf("%s: %s", entry.ConfigKey, err.Error())
		}
	}

	return nil
}

func (snc *Agent) createPidFile() {
	// write the pid id if file path is defined
	if snc.Flags.Pidfile == "" {
		return
	}
	// check existing pid
	if snc.checkStalePidFile() {
		LogStderrf("WARNING: removing stale pidfile %s", snc.Flags.Pidfile)
	}

	err := os.WriteFile(snc.Flags.Pidfile, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600)
	if err != nil {
		LogStderrf("ERROR: Could not write pidfile: %s", err.Error())
		snc.CleanExit(ExitCodeError)
	}
}

func (snc *Agent) checkStalePidFile() bool {
	pid, err := utils.ReadPid(snc.Flags.Pidfile)
	if err != nil {
		return false
	}

	procs, err := os.FindProcess(pid)
	if err != nil {
		return false
	}

	err = procs.Signal(syscall.Signal(0))
	if err == nil {
		LogStderrf("ERROR: worker already running: %d", pid)
		snc.CleanExit(ExitCodeError)
	}

	return true
}

func (snc *Agent) deletePidFile() {
	if snc.Flags.Pidfile != "" {
		os.Remove(snc.Flags.Pidfile)
	}
}

// Version returns version including Revision number
func (snc *Agent) Version() string {
	if Branch != "" && Branch != "main" && Revision != "" {
		return fmt.Sprintf("v0.01.%s", Revision)
	}
	if Revision != "" {
		return fmt.Sprintf("v%s.%s", VERSION, Revision)
	}

	return fmt.Sprintf("v%s", VERSION)
}

// PrintVersion prints the version.
func (snc *Agent) PrintVersion() {
	fmt.Fprintf(os.Stdout, "%s %s (Build: %s, %s)\n", NAME, snc.Version(), Build, runtime.Version())

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return
	}

	if snc.Flags == nil || snc.Flags.Verbose < 1 {
		return
	}

	fmt.Fprintf(os.Stdout, "internal check libraries:\n")
	for _, lib := range info.Deps {
		switch {
		case strings.Contains(lib.Path, "/check_snclient"),
			strings.Contains(lib.Path, "/check_prometheus"),
			snc.Flags.Verbose >= 2:
			fmt.Fprintf(os.Stdout, "  - %-50s - %s\n", lib.Path, lib.Version)
		}
	}
}

func (snc *Agent) checkFlags() {
	if snc.Flags.ProfilePort != "" {
		if snc.Flags.ProfileCPU != "" || snc.Flags.ProfileMem != "" {
			LogStderrf("ERROR: either use -debug-profile or -cpu/memprofile, not both")
			os.Exit(ExitCodeError)
		}

		snc.startPProfiler(snc.Flags.ProfilePort)
	}

	if snc.Flags.ProfileCPU != "" {
		runtime.SetBlockProfileRate(BlockProfileRateInterval)

		cpuProfileHandler, err := os.Create(snc.Flags.ProfileCPU)
		if err != nil {
			LogStderrf("ERROR: could not create CPU profile: %s", err.Error())
			os.Exit(ExitCodeError)
		}

		if err := pprof.StartCPUProfile(cpuProfileHandler); err != nil {
			LogStderrf("ERROR: could not start CPU profile: %s", err.Error())
			os.Exit(ExitCodeError)
		}

		snc.cpuProfileHandler = cpuProfileHandler
	}

	if snc.Flags.DeadlockTimeout <= 0 {
		deadlock.Opts.Disable = true
	} else {
		deadlock.Opts.Disable = false
		deadlock.Opts.DeadlockTimeout = time.Duration(snc.Flags.DeadlockTimeout) * time.Second
		deadlock.Opts.LogBuf = NewLogWriter("Error")
	}
}

func (snc *Agent) CleanExit(exitCode int) {
	snc.deletePidFile()

	if snc.Flags.ProfileCPU != "" {
		pprof.StopCPUProfile()
		snc.cpuProfileHandler.Close()
		log.Infof("cpu profile written to: %s", snc.Flags.ProfileCPU)
	}

	os.Exit(exitCode)
}

func (snc *Agent) logPanicExit() {
	if r := recover(); r != nil {
		log.Errorf("********* PANIC *********")
		log.Errorf("Panic: %s", r)
		log.Errorf("**** Stack:")
		log.Errorf("%s", debug.Stack())
		log.Errorf("*************************")
		snc.deletePidFile()
		os.Exit(ExitCodeError)
	}
}

func (snc *Agent) logPanicRecover() {
	if r := recover(); r != nil {
		log.Errorf("********* PANIC *********")
		log.Errorf("Panic: %s", r)
		log.Errorf("**** Stack:")
		log.Errorf("%s", debug.Stack())
		log.Errorf("*************************")
	}
}

// RunCheck calls check by name and returns the check result.
func (snc *Agent) RunCheck(name string, args []string) *CheckResult {
	return snc.RunCheckWithContext(context.TODO(), name, args, 0, nil, false)
}

// RunCheckWithContext calls check by name and returns the check result.
// secCon configuration section will be used to check for nasty characters and allowed arguments.
func (snc *Agent) RunCheckWithContext(ctx context.Context, name string, args []string, timeoutOverride time.Duration, transportConf *ConfigSection, skipAlias bool) *CheckResult {
	start := time.Now()
	res, chk := snc.runCheck(ctx, name, args, timeoutOverride, transportConf, false, skipAlias)
	if res.Raw == nil || res.Raw.showHelp == 0 {
		if chk != nil {
			res.Finalize(chk.timezone)
		} else {
			res.Finalize(nil)
		}
	}
	log.Debugf("check %s took %s to finish", name, time.Since(start))

	return res
}

func (snc *Agent) runCheck(ctx context.Context, name string, args []string, timeoutOverride time.Duration, transportConf *ConfigSection, skipAllowedCheck, skipAlias bool) (*CheckResult, *CheckData) {
	log.Tracef("command: %s", name)
	log.Tracef("args: %#v", args)
	if deadline, ok := ctx.Deadline(); ok {
		log.Tracef("ctx deadline: %s", time.Until(deadline).String())
	}
	check, ok := snc.getCheck(name, skipAlias)
	if !ok {
		return &CheckResult{
			State:  CheckExitUnknown,
			Output: fmt.Sprintf("${status} - No such check: %s", name),
		}, nil
	}

	handler := check.Handler()
	chk := handler.Build()
	parsedArgs, err := chk.parseArgs(args)
	if err != nil {
		return &CheckResult{
			State:  CheckExitUnknown,
			Output: fmt.Sprintf("${status} - %s", err.Error()),
		}, chk
	}

	if chk.showHelp > 0 {
		return snc.runHelp(ctx, chk, handler), chk
	}

	if !skipAllowedCheck {
		err = snc.checkAllowed(name, chk, handler, args, ArgumentList(parsedArgs).RawList(), transportConf)
		if err != nil {
			return &CheckResult{
				State:  CheckExitUnknown,
				Output: err.Error(),
			}, chk
		}
	}

	if !chk.argsPassthrough && snc.Flags != nil && snc.Flags.Mode == ModeOneShot {
		chk.checkThresholdKeywordsAgainstAttributeNames()
		LogDebug(chk.checkFilterKeywordsAgainstAttributeNames())
	}

	if timeoutOverride > 0 {
		chk.timeout = timeoutOverride
	}

	ctx, cancel := context.WithTimeout(ctx, chk.timeout+(1*time.Second))
	defer cancel()

	res, err := handler.Check(ctx, snc, chk, parsedArgs)
	if err != nil {
		return &CheckResult{
			State:  CheckExitUnknown,
			Output: fmt.Sprintf("${status} - %s", err.Error()),
		}, chk
	}

	return res, chk
}

// check allowed arguments and nasty characters settings.
func (snc *Agent) checkAllowed(command string, chk *CheckData, handler CheckHandler, fullArgs, parsedArgs []string, transportConf *ConfigSection) error {
	log.Tracef("check allowed: chk:%T cmd:%s: %#v // %#v // %#v", handler, command, fullArgs, chk.rawArgs, parsedArgs)
	var chkConfig *ConfigSection
	switch hdl := handler.(type) {
	case *CheckAlias:
		chkConfig = hdl.config
	case *CheckWrap:
		chkConfig = hdl.config
	}

	// this is the config section from ex.: the script or command alias config
	argsOk := false
	nastyOk := false
	ctrlOk := false
	if chkConfig != nil {
		_, argsOk, _ = chkConfig.GetBool("allow arguments")
		_, nastyOk, _ = chkConfig.GetBool("allow nasty characters")
		_, ctrlOk, _ = chkConfig.GetBool("allow control characters")
		switch {
		case !checkAllowArguments(chkConfig, chk.rawArgs):
			return fmt.Errorf("exception processing request: request contained arguments (check the allow arguments option)")
		case !checkControlCharacters(chkConfig, "", chk.rawArgs):
			return fmt.Errorf("exception processing request: request contained illegal control characters (check the allow control characters option)")
		case !checkNastyCharacters(chkConfig, "", chk.rawArgs):
			return fmt.Errorf("exception processing request: request contained illegal characters (check the allow nasty characters option)")
		}
	}

	// this is the config section from ex.: the nrpe listener or the web listener
	// only check passed through and unknown arguments here. Known arguments are validated already.
	if transportConf != nil {
		switch {
		case !argsOk && !checkAllowArguments(transportConf, chk.rawArgs):
			return fmt.Errorf("exception processing request: request contained arguments (check the allow arguments option)")
		case !ctrlOk && !checkControlCharacters(transportConf, command, fullArgs):
			return fmt.Errorf("exception processing request: request contained illegal control characters (check the allow control characters option)")
		case !nastyOk && !checkNastyCharacters(transportConf, command, parsedArgs):
			return fmt.Errorf("exception processing request: request contained illegal characters (check the allow nasty characters option)")
		}
	}

	return nil
}

// build help output and return checkresult with help text
func (snc *Agent) runHelp(ctx context.Context, chk *CheckData, handler CheckHandler) *CheckResult {
	state := CheckExitUnknown
	if chk.showHelp == Markdown {
		state = CheckExitOK
	}

	var help string
	switch builtin := handler.(type) {
	case *CheckBuiltin:
		help = builtin.Help(ctx, snc, chk, chk.showHelp)
	case *CheckAlias:
		alias, ok := snc.getCheck(builtin.command, true)
		if ok {
			realChk := alias.Handler().Build()
			help = realChk.Help(chk.showHelp)
		}
	default:
		help = chk.Help(chk.showHelp)
	}

	return &CheckResult{
		Raw:    chk,
		State:  state,
		Output: help,
	}
}

func (snc *Agent) getCheck(name string, skipAlias bool) (_ *CheckEntry, ok bool) {
	if snc.runSet != nil {
		if !skipAlias {
			if chk, ok := snc.runSet.cmdAliases[name]; ok {
				return &chk, ok
			}
		}
		if chk, ok := snc.runSet.cmdWraps[name]; ok {
			return &chk, ok
		}
	}

	if chk, ok := AvailableChecks[name]; ok {
		return &chk, ok
	}

	return nil, false
}

func (snc *Agent) buildStartupMsg() string {
	platform, _, pversion, err := host.PlatformInformation()
	if err != nil {
		log.Debugf("failed to get platform information: %s", err.Error())
	}
	hostid, err := os.Hostname()
	if err != nil {
		log.Debugf("failed to get platform host id: %s", err.Error())
	}
	usr, err := user.Current()
	if err != nil {
		log.Debugf("failed to get current user: %s", err.Error())
	}
	extra := ""
	if runtime.GOOS == "linux" {
		extra = fmt.Sprintf(" - capabilities:%v", HasCapabilities())
	}

	msg := fmt.Sprintf("%s starting (version:v%s.%s - build:%s - host:%s - pid:%d - os:%s %s - arch:%s - %s - user:%s%s)",
		NAME, VERSION, Revision, Build, hostid, os.Getpid(), platform, pversion, runtime.GOARCH, runtime.Version(), usr.Username, extra)

	return msg
}

func (snc *Agent) createLogger(config *Config) {
	conf := snc.config.Section("/settings/log")
	if config != nil {
		conf = config.Section("/settings/log")
	}

	snc.applyLogLevel(conf)
	setLogFile(snc, conf)
}

func (snc *Agent) applyLogLevel(conf *ConfigSection) {
	level, ok := conf.GetString("level")
	if !ok {
		level = "info"
	}

	if snc.Flags.Quiet {
		level = "error"
	}

	if snc.Flags.LogLevel != "" {
		level = snc.Flags.LogLevel
	}

	trace2 := false

	// env beats config file
	env := os.Getenv("SNCLIENT_VERBOSE")
	switch env {
	case "":
	case "1":
		level = "verbose"
	case "2":
		level = "trace"
	case "3":
		level = "trace"
		trace2 = true
	default:
		level = env
	}

	// command line options beats env
	switch {
	case snc.Flags.Verbose >= 3:
		level = "trace"
		trace2 = true
	case snc.Flags.Verbose >= 2:
		level = "trace"
	case snc.Flags.Verbose >= 1:
		level = "debug"
	}
	setLogLevel(level)
	if trace2 {
		log.SetVerbosity(LogVerbosityTrace2)
	}
}

func InjectLogLevelArgs(args []string, flags *AgentFlags, pos string) (newArgs []string) {
	switch pos {
	case "front":
		switch {
		case flags.Verbose >= 3:
			newArgs = append([]string{"-vvv"}, args...)
			log.Tracef("prepending -vvv to the check arguments")

			return newArgs
		case flags.Verbose >= 2:
			newArgs = append([]string{"-vv"}, args...)
			log.Tracef("prepending -vv to the check arguments")

			return newArgs
		case flags.Verbose >= 1:
			newArgs = append([]string{"-v"}, args...)
			log.Tracef("prepending -v to the check arguments")

			return newArgs
		}
	case "back":
		switch {
		case flags.Verbose >= 3:
			newArgs = append(args, "-vvv")
			log.Tracef("appending -vvv to the check arguments")

			return newArgs
		case flags.Verbose >= 2:
			newArgs = append(args, "-vv")
			log.Tracef("appending -vv to the check arguments")

			return newArgs
		case flags.Verbose >= 1:
			newArgs = append(args, "-v")
			log.Tracef("appending -v to the check arguments")

			return newArgs
		}
	default:
		log.Panicf("unsupported position, use front|back.")
	}

	return args
}

// CheckUpdateBinary checks if we run as snclient.update.exe and if so, move that file in place and restart
// depending on the permissions, re-exec into the update binary
func (snc *Agent) CheckUpdateBinary(mode string) {
	tmpUpdateFile, executable := snc.buildUpdateFile(GlobalMacros["exe-full"])

	if utils.IsFile(tmpUpdateFile) != nil {
		// tmp update file does not exist, but the target update file does
		if runtime.GOOS != "windows" && utils.IsFile(executable) == nil && executable != GlobalMacros["exe-full"] {
			if err := snc.checkFileOwner(executable); err != nil {
				log.Debugf("[update] owner check %s: %s", executable, err.Error())
				log.Errorf("[update] refusing to exec into %s, owner mismatch", executable)

				return
			}

			// exec into the updated file when started with the previous version
			log.Debugf("re-exec into updated version: %s", executable)
			snc.stop()
			snc.finishUpdate(executable, mode)
		}

		// tmp update file does not exist, do nothing
		return
	}

	if GlobalMacros["exe-full"] == executable {
		// remove update files, we might have started into that right now
		os.Remove(tmpUpdateFile)

		return
	}

	log.Debugf("started as %s, moving updated file %s to %s", GlobalMacros["exe-full"], tmpUpdateFile, executable)

	// create a copy of our update file which will be moved later
	tmpPath := executable + ".tmp"
	defer os.Remove(tmpPath)
	err := utils.CopyFile(tmpUpdateFile, tmpPath)
	if err != nil {
		log.Errorf("copy: %s", err.Error())

		return
	}

	if runtime.GOOS == "windows" && mode == "winservice" {
		// stop service, so we can replace the binary
		cmd := exec.CommandContext(context.TODO(), "net", "stop", "snclient")
		output, err2 := cmd.CombinedOutput()
		log.Tracef("[update] net stop snclient: %s", strings.TrimSpace(string(output)))
		if err2 != nil {
			log.Debugf("net stop snclient failed: %s", err2.Error())
		}
	}

	// move the file in place
	err = os.Rename(tmpPath, executable)
	if err != nil {
		log.Errorf("move update failed: %s", err.Error())

		return
	}

	snc.stop()
	snc.finishUpdate(executable, mode)
}

// returns the temporary location during an update and the target location for the update binary
func (snc *Agent) buildUpdateFile(executable string) (tmpUpdateFile, updateFile string) {
	executable = strings.TrimSuffix(strings.TrimSuffix(executable, GlobalMacros["file-ext"]), ".update")
	updateFile = executable + GlobalMacros["file-ext"]
	tmpUpdateFile = executable + ".update" + GlobalMacros["file-ext"]

	// check if path is writable, if not, use the temp folder
	dir := filepath.Dir(tmpUpdateFile)
	if err := utils.IsWritable(dir); err != nil {
		tmpDir := snc.getCacheFolder()
		log.Tracef("update target folder %s is not writable, using tmp folder %s", dir, tmpDir)
		tmpUpdateFile = filepath.Join(tmpDir, filepath.Base(tmpUpdateFile))
		log.Tracef("update file path %s is not writable, using cache folder file %s", dir, tmpUpdateFile)
		updateFile = filepath.Join(tmpDir, filepath.Base(updateFile))
	}

	return tmpUpdateFile, updateFile
}

func (snc *Agent) restartWatcherCb(restartCb func()) {
	binFile := GlobalMacros["exe-full"]
	lastStat := map[string]*fs.FileInfo{}
	files := []string{}
	files = append(files, snc.runSet.files...)
	files = slices.AppendSeq(files, maps.Keys(snc.config.alreadyIncluded))
	files = append(files, binFile)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		<-ticker.C
		if !snc.IsRunning() {
			return
		}

		for _, file := range files {
			stat, err := os.Stat(file)
			if err != nil {
				continue
			}
			last, ok := lastStat[file]
			if !ok {
				lastStat[file] = &stat

				continue
			}

			if stat.ModTime().After((*last).ModTime()) {
				log.Infof("%s has changed on disk, restarting...", file)
				restartCb()
			}
			lastStat[file] = &stat
		}
	}
}

func fixReturnCodes(output, stderr *string, exitCode *int64, timeout time.Duration, cmd *exec.Cmd, procState *os.ProcessState, err error) {
	log.Tracef("stdout: \n%s", *output)
	log.Tracef("stderr: \n%s", *stderr)
	log.Tracef("exitCode: %d", *exitCode)
	log.Tracef("timeout: %s", timeout.String())
	log.Tracef("error: %#v", err)
	log.Tracef("state: %#v", procState)
	if err != nil {
		*exitCode = CheckExitUnknown
		switch {
		case errors.Is(err, fs.ErrNotExist):
			log.Warnf("plugin not found: %s", err.Error())
			*exitCode = 127
		case errors.Is(err, fs.ErrPermission):
			log.Warnf("no permissions: %s", err.Error())
			*exitCode = 126
		case errors.Is(err, context.DeadlineExceeded):
			*output = fmt.Sprintf("UNKNOWN - script run into timeout after %s\n%s%s", timeout.String(), *output, *stderr)
		case procState == nil:
			log.Warnf("system error: %s", err.Error())
			*output = fmt.Sprintf("UNKNOWN - %s", err.Error())
		default:
			*output = fmt.Sprintf("UNKNOWN - script error %s\n%s%s", err.Error(), *output, *stderr)
		}
	}

	if *exitCode >= 0 && *exitCode <= 3 {
		return
	}
	if *exitCode == 126 {
		*output = fmt.Sprintf("UNKNOWN - Return code of %d is out of bounds. Make sure the plugin you're trying to run is executable.\n%s", *exitCode, *output)
		*exitCode = CheckExitUnknown

		return
	}
	if *exitCode == 127 {
		cwd, _ := os.Getwd()
		if cmd.Dir != "" {
			cwd = cmd.Dir
		}
		*output = fmt.Sprintf("UNKNOWN - Return code of %d is out of bounds. Make sure the plugin you're trying to run actually exists (current working directory: %s).\n%s", *exitCode, cwd, *output)
		*exitCode = CheckExitUnknown

		return
	}
	if waitStatus, ok := procState.Sys().(syscall.WaitStatus); ok {
		if waitStatus.Signaled() {
			*output = fmt.Sprintf("UNKNOWN - Return code of %d is out of bounds. Plugin exited by signal: %s.\n%s", waitStatus.Signal(), waitStatus.Signal(), *output)
			*exitCode = CheckExitUnknown

			return
		}
	}

	*output = fmt.Sprintf("UNKNOWN - Return code of %d is out of bounds.\n%s", *exitCode, *output)
	*exitCode = CheckExitUnknown
}

func catchOutputErrors(command, stderr *string, exitCode *int64) {
	// cmd.exe did not find script
	if *exitCode != 0 {
		return
	}

	cmd := strings.Fields(*command)
	if !strings.HasSuffix(cmd[0], "cmd.exe") && !strings.HasSuffix(cmd[0], "powershell.exe") {
		return
	}

	// catch powershell errors which would result in exit code 0 otherwise
	if strings.Contains(*stderr, "CategoryInfo") &&
		strings.Contains(*stderr, "FullyQualifiedErrorId") {
		*exitCode = ExitCodeUnknown
	}
}

// runs check command (makes sure exit code is from 0-3)
func (snc *Agent) runExternalCheckString(ctx context.Context, command string, timeout time.Duration) (stdout, stderr string, exitCode int64, err error) {
	cmd, err := snc.MakeCmd(ctx, command)
	var procState *os.ProcessState
	if err == nil {
		stdout, stderr, exitCode, procState, err = snc.runExternalCommand(ctx, cmd, timeout)
	}
	fixReturnCodes(&stdout, &stderr, &exitCode, timeout, cmd, procState, err)

	return stdout, stderr, exitCode, err
}

// runs command and does not touch exit code and such (timeout is in seconds)
func (snc *Agent) execCommand(ctx context.Context, command string, timeout time.Duration) (stdout, stderr string, exitCode int64, err error) {
	cmd, err := snc.MakeCmd(ctx, command)
	if err == nil {
		stdout, stderr, exitCode, _, err = snc.runExternalCommand(ctx, cmd, timeout)
	}

	return stdout, stderr, exitCode, err
}

// run command and return raw output and exit code
func (snc *Agent) runExternalCommand(ctx context.Context, cmd *exec.Cmd, timeout time.Duration) (stdout, stderr string, exitCode int64, proc *os.ProcessState, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// byte buffer for output
	var errbuf bytes.Buffer
	var outbuf bytes.Buffer
	cmd.Stdout = &outbuf
	cmd.Stderr = &errbuf

	workDir, _ := snc.config.Section("/paths").GetString("shared-path")
	if err = utils.IsFolder(workDir); err != nil {
		return "", "", ExitCodeUnknown, nil, fmt.Errorf("invalid shared-path %s: %s", workDir, err.Error())
	}
	cmd.Dir = workDir

	// capabilities are bound to threads, so make sure we are on the same thread when we drop them and execute the command
	runtime.LockOSThread()
	if cErr := clearInheritableCaps(); cErr != nil {
		log.Errorf("command error: %s", cErr)

		return "", "", ExitCodeUnknown, nil, cErr
	}

	err = cmd.Start()
	if err != nil && cmd.ProcessState == nil {
		runtime.UnlockOSThread()

		return "", "", ExitCodeUnknown, nil, fmt.Errorf("proc: %w", err)
	}
	runtime.UnlockOSThread()

	// https://github.com/golang/go/issues/18874
	// timeout does not work for child processes and/or if file handles are still open
	go procTimeoutGuard(ctx, snc, cmd.Process)

	err = cmd.Wait()
	cancel()
	if err != nil && cmd.ProcessState == nil {
		return "", "", ExitCodeUnknown, nil, fmt.Errorf("proc: %w", err)
	}

	state := cmd.ProcessState
	ctxErr := ctx.Err()
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return "", "", ExitCodeUnknown, state, fmt.Errorf("timeout: %w", ctxErr)
	}

	if waitStatus, ok := state.Sys().(syscall.WaitStatus); ok {
		exitCode = int64(waitStatus.ExitStatus())
	}

	// extract stdout and stderr
	stdout = string(bytes.TrimSpace(bytes.Trim(outbuf.Bytes(), "\x00")))
	stderr = string(bytes.TrimSpace(bytes.Trim(errbuf.Bytes(), "\x00")))

	catchOutputErrors(&cmd.Path, &stderr, &exitCode)

	log.Tracef("exit: %d", exitCode)
	logTraceStringTrimmed("stdout", stdout)
	logTraceStringTrimmed("stderr", stderr)

	return stdout, stderr, exitCode, state, nil
}

// returns the timeout for builtin external commands
func (snc *Agent) getBuiltinCmdTimeout() time.Duration {
	defaultSection := snc.config.Section("/settings/default")
	timeout, ok, _ := defaultSection.GetDuration("timeout")
	if !ok || timeout <= 0 {
		return DefaultCmdTimeout
	}

	return timeout
}

func procTimeoutGuard(ctx context.Context, snc *Agent, proc *os.Process) {
	defer snc.logPanicExit()
	<-ctx.Done() // wait till command runs into timeout or is finished (canceled)
	if proc == nil {
		return
	}
	cmdErr := ctx.Err()
	if cmdErr == nil {
		return
	}
	log.Tracef("procTimeoutGuard: (%#T) %s", cmdErr, cmdErr.Error())
	switch {
	case errors.Is(cmdErr, context.DeadlineExceeded):
		// timeout
		processTimeoutKill(proc)
	case errors.Is(cmdErr, context.Canceled):
		// context canceled means either normal exit or the client context was canceled
		// either way, make sure there is no lingering process
		processKill(proc)

		return
	}
}

func (snc *Agent) verifyPassword(confPassword, userPassword string) bool {
	if confPassword == "" {
		log.Warnf("configured password in ini file is empty, deny all access -> 403")

		return false
	}

	// no login with default password
	if confPassword == DefaultPassword {
		log.Warnf("configured password in ini file matches default password, deny all access -> 403")

		return false
	}

	// hashed password?
	fields := strings.SplitN(confPassword, ":", 2)
	if len(fields) == 2 {
		switch strings.ToLower(fields[0]) {
		case "sha256":
			confPassword = fields[1]
			var err error
			userPassword, err = utils.Sha256Sum(userPassword)
			if err != nil {
				log.Errorf("sha256 failed: %s", err.Error())

				return false
			}
		default:
			log.Errorf("unsupported hash algorithm: %s", fields[0])
		}
	}

	if confPassword == userPassword {
		return true
	}

	log.Warnf("password mismatch -> 403")

	return false
}

// setDefaultPaths sets and returns defaults from the /paths config section
func (snc *Agent) setDefaultPaths(config *Config, configFiles []string) *ConfigSection {
	// set default exe-path path
	pathSection := config.Section("/paths")
	exe, ok := pathSection.GetString("exe-path")
	switch {
	case ok && exe != "":
		log.Warnf("exe-path should not be set manually, it will be overwritten anyway")

		fallthrough
	default:
		pathSection.Set("exe-path", GlobalMacros["exe-path"])
	}

	// set default shared-path path to base dir of first config file or current directory as fallback.
	shared, ok := pathSection.GetString("shared-path")
	if !ok || shared == "" {
		switch {
		case len(configFiles) > 0:
			pathSection.Set("shared-path", filepath.Dir(configFiles[0]))
		default:
			path, _ := os.Getwd()
			pathSection.Set("shared-path", path)
		}
	}

	// scripts points to %{shared-path}/scripts unless set otherwise
	scripts, ok := pathSection.GetString("scripts")
	if !ok || scripts == "" {
		pathSection.Set("scripts", filepath.Join(pathSection.data["shared-path"], "scripts"))
	}

	// scripts points to %{shared-path}/scripts unless set otherwise
	certs, ok := pathSection.GetString("certificate-path")
	if !ok || certs == "" {
		pathSection.Set("certificate-path", pathSection.data["shared-path"])
	}

	return pathSection
}

// MakeCmd returns the Cmd struct to execute the named program with the given arguments.
//
// It first searches PATH and ${scripts} for relative filenames.
// If that fails, it assumes that the path contains spaces.
// It appends arguments one at a time until it finds a valid command path.
func (snc *Agent) MakeCmd(ctx context.Context, command string) (*exec.Cmd, error) {
	// wrap the platform specific command builder
	cmd, err := snc.makeCmd(ctx, command)
	workingDirectory, _ := os.Getwd()
	switch {
	case err != nil:
		return nil, err
	case cmd.Args != nil:
		log.Tracef("command object:\n path: %s\n args: %v\n dir: %s\n workingDirectory: %s\n SysProcAttr: %#v\n", cmd.Path, cmd.Args, cmd.Dir, workingDirectory, cmd.SysProcAttr)
	default:
		log.Tracef("command object:\n path: %s\n args: (none)\n dir: %s\n workingDirectory: %s\n SysProcAttr: %#v\n", cmd.Path, cmd.Dir, workingDirectory, cmd.SysProcAttr)
	}

	return cmd, err
}

// redirect log output from 3rd party process to main log file
func (snc *Agent) passthroughLogs(name, prefix string, logFn func(f string, v ...any), pipeFn func() (io.ReadCloser, error)) {
	pipe, err := pipeFn()
	if err != nil {
		log.Errorf("failed to connect to %s: %s", name, err.Error())

		return
	}
	read := bufio.NewReader(pipe)
	go func() {
		defer snc.logPanicExit()
		for {
			line, _, err := read.ReadLine()
			if err != nil {
				break
			}

			lineStr := string(line)
			if len(line) > 0 {
				logFn("%s%s", prefix, lineStr)
			}
		}
	}()
}

// returns inventory structure
func (snc *Agent) GetInventory(ctx context.Context, modules []string) map[string]any {
	hostID, err := os.Hostname()
	if err != nil {
		log.Errorf("failed to get host id: %s", err.Error())
	}

	return (map[string]any{
		"inventory": snc.getCachedInventory(ctx, modules),
		"localtime": time.Now().Unix(),
		"snclient": map[string]any{
			"version":   snc.Version(),
			"build":     Build,
			"arch":      runtime.GOARCH,
			"os":        runtime.GOOS,
			"hostname":  hostID,
			"starttime": float64(snc.runSet.startTime.UnixMilli()) / 1000,
		},
	})
}

func (snc *Agent) getCachedInventory(ctx context.Context, modules []string) *Inventory {
	if len(modules) > 0 {
		return snc.buildInventory(ctx, modules)
	}

	return snc.invCache.Get(ctx, snc)
}

func (snc *Agent) listExporter() (listData []map[string]string) {
	listData = make([]map[string]string, 0)

	if snc.Flags.Mode != ModeServer && snc.Listeners == nil || len(snc.Listeners.modules) == 0 {
		LogDebug(snc.initModules("listener", AvailableListeners, snc.runSet, snc.runSet.listeners))
		snc.Listeners = snc.runSet.listeners
	}

	for _, l := range snc.Listeners.modules {
		if j, ok := l.(ExporterListenerExposed); ok {
			listData = append(listData, j.JSON()...)
		}
	}

	return listData
}

func setScriptsRoot(config *Config) {
	// add script root
	scriptsSection := config.Section("/settings/external scripts")
	scriptRoot, ok := scriptsSection.GetString("script root")
	if ok {
		pathSection := config.Section("/paths")
		pathSection.Set("script root", scriptRoot)

		// reset cached default macros
		config.ResetDefaultMacros()
	}
}

func pkgArch(arch string) string {
	switch arch {
	case "386":
		return "i386"
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return "unknown"
	}
}

// check configuration if profiler needs to be stopped or started
func (snc *Agent) checkConfigProfiler(config *Config) {
	// do not touch profile server if started from command args
	if snc.Flags.ProfilePort != "" {
		return
	}

	if enabled, _, _ := config.Section("/modules").GetBool("PProfiler"); !enabled {
		snc.stopPProfiler()

		return
	}

	port, _ := config.Section("/settings/PProfiler/server").GetString("port")
	if port == "" {
		snc.stopPProfiler()

		return
	}

	snc.startPProfiler(port)
}

// start the global profiler
func (snc *Agent) startPProfiler(port string) {
	if snc.profileServer != nil {
		log.Warnf("pprof profiler already listening at http://%s/debug/pprof/ (not starting again)", snc.profileServer.Addr)

		return
	}

	runtime.SetBlockProfileRate(BlockProfileRateInterval)
	runtime.SetMutexProfileFraction(BlockProfileRateInterval)

	go func() {
		// make sure we log panics properly
		defer snc.logPanicExit()

		server := &http.Server{
			Addr:              port,
			ReadTimeout:       DefaultSocketTimeout,
			ReadHeaderTimeout: DefaultSocketTimeout,
			WriteTimeout:      DefaultProfilerTimeout,
			IdleTimeout:       DefaultSocketTimeout,
			Handler:           http.DefaultServeMux,
		}

		log.Warnf("pprof profiler listening at http://%s/debug/pprof/ (make sure to use a binary without -trimpath, ex. from make builddebug)", port)
		err := server.ListenAndServe()
		snc.profileServer = server
		if err != nil {
			snc.profileServer = nil
			log.Debugf("http.ListenAndServe finished with: %e", err)
		}
	}()
}

// stop the global profiler
func (snc *Agent) stopPProfiler() {
	if snc.profileServer == nil {
		return
	}
	snc.profileServer.Close()
	snc.profileServer = nil
}

// counterCreate creates a new counter and adds some logging
func (snc *Agent) counterCreate(category, key string, bufferLength, interval time.Duration) {
	log.Tracef("creating counter %s.%s (buffer: %s)", category, key, bufferLength.String())
	snc.Counter.Create(category, key, bufferLength, interval)
}

func checkAllowArguments(conf *ConfigSection, args []string) bool {
	allowed, _, err := conf.GetBool("allow arguments")
	if err != nil {
		log.Errorf("config error: %s", err.Error())

		return false
	}

	if allowed {
		return true
	}

	return len(args) == 0
}

// containsControlCharacters checks for ascii control characters in cmd and arguments. Returns true if found some.
func containsControlCharacters(val string) bool {
	// check for control sequences
	for _, r := range val {
		if unicode.IsControl(r) {
			return true
		}
	}

	return false
}

// containsNastyCharacters checks for nasty characters in cmd and arguments. Returns true if found some.
func containsNastyCharacters(val, nastyChars string) bool {
	return strings.ContainsAny(val, nastyChars)
}

// checkNastyCharacters checks for nasty characters in cmd and arguments. Returns true if safe.
func checkNastyCharacters(conf *ConfigSection, cmd string, args []string) bool {
	allowed, _, err := conf.GetBool("allow nasty characters")
	if err != nil {
		log.Errorf("config error: %s", err.Error())

		return false
	}

	if allowed {
		return true
	}

	nastyChars, ok := conf.GetString("nasty characters")
	if !ok {
		nastyChars = DefaultNastyCharacters
	}

	if containsNastyCharacters(cmd, nastyChars) {
		log.Debugf("command string contained nasty character: %s", cmd)

		return false
	}

	for i, arg := range args {
		if containsNastyCharacters(arg, nastyChars) {
			log.Debugf("cmd arg (#%d) contained nasty character", i)
			log.Tracef("cmd arg (#%d) contained nasty character: '%s'", i, arg)

			return false
		}
	}

	return true
}

// checkControlCharacters checks for ascii control characters in cmd and arguments. Returns true if safe.
func checkControlCharacters(conf *ConfigSection, cmd string, args []string) bool {
	allowed, _, err := conf.GetBool("allow control characters")
	if err != nil {
		log.Errorf("config error: %s", err.Error())

		return false
	}

	if allowed {
		return true
	}

	if containsControlCharacters(cmd) {
		log.Debugf("command string contained ascii control character: %s", cmd)

		return false
	}

	for i, arg := range args {
		if containsControlCharacters(arg) {
			log.Debugf("cmd arg (#%d) contained nasty character", i)
			log.Tracef("cmd arg (#%d) contained nasty character: '%s'", i, arg)

			return false
		}
	}

	return true
}

func unescapeNastyCharacters(value string) string {
	var builder strings.Builder
	builder.Grow(len(value))

	for idx := 0; idx < len(value); idx++ {
		if value[idx] != '\\' || idx+1 >= len(value) {
			builder.WriteByte(value[idx])

			continue
		}

		switch value[idx+1] {
		case 'n':
			builder.WriteByte('\n')
			idx++
		case 'r':
			builder.WriteByte('\r')
			idx++
		case 't':
			builder.WriteByte('\t')
			idx++
		case '\\':
			builder.WriteByte('\\')
			idx++
		default:
			builder.WriteByte('\\')
		}
	}

	return builder.String()
}

func (snc *Agent) adjustMemoryAndGCLimits() {
	// make garbage collector more aggressive
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(DefaultGCPercentage)
		log.Debugf("limits: GOGC=%d%%", DefaultGCPercentage)
	} else {
		log.Debugf("limits: GOGC=%s%%", os.Getenv("GOGC"))
	}
}

// appendProcs appends process information to the check result details. It fetches the list of processes and sorts them by CPU or memory usage
func appendProcs(ctx context.Context, check *CheckData, numProcs int64, showArgs bool, sortBy string) error {
	format := "%-8s %-8s %-8s %-8s %-8s %-8s %-8s %s\n"
	check.result.Details = fmt.Sprintf(format,
		"USER", "PID", "%CPU", "%MEM", "VSC", "RSS", "TIME", "COMMAND")

	procs, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return fmt.Errorf("fetching processes failed: %s", err.Error())
	}

	sortable := []sortableProc{}
	for _, proc := range procs {
		cpuPerc, err := proc.CPUPercentWithContext(ctx)
		if err != nil {
			continue
		}
		memPerc, err := proc.MemoryPercentWithContext(ctx)
		if err != nil {
			continue
		}
		sortable = append(sortable, sortableProc{
			cpuPercent: cpuPerc,
			memPercent: memPerc,
			proc:       proc,
		})
	}

	switch sortBy {
	case "cpu":
		slices.SortFunc(sortable, func(a, b sortableProc) int {
			return cmp.Compare(b.cpuPercent, a.cpuPercent)
		})
	case "mem":
		slices.SortFunc(sortable, func(a, b sortableProc) int {
			return cmp.Compare(b.memPercent, a.memPercent)
		})
	default:
		return fmt.Errorf("invalid sortBy value: %s", sortBy)
	}

	added := 0
	for _, proc := range sortable {
		cmdLine, err := proc.proc.CmdlineWithContext(ctx)
		if err != nil {
			continue
		}
		exe, _ := buildExeAndFilename(ctx, proc.proc, cmdLine)
		if cmdLine == "" || !showArgs {
			cmdLine = exe
		}

		username, _ := proc.proc.Username()
		memInfo, err := proc.proc.MemoryInfoWithContext(ctx)
		if err != nil {
			continue
		}
		times, err := proc.proc.TimesWithContext(ctx)
		if err != nil {
			continue
		}

		check.result.Details += fmt.Sprintf(
			format,
			username,
			fmt.Sprintf("%d", proc.proc.Pid),
			fmt.Sprintf("%.1f", proc.cpuPercent),
			fmt.Sprintf("%.1f", proc.memPercent),
			humanize.Bytes(memInfo.VMS),
			humanize.Bytes(memInfo.RSS),
			fmt.Sprintf("%.1f", times.User+times.System),
			cmdLine,
		)
		added++

		if added >= int(numProcs) {
			break
		}
	}

	return nil
}

func buildExeAndFilename(ctx context.Context, proc *process.Process, cmdLine string) (exe, filename string) {
	colonMatch := procCmdLineNamePrefixColonRe.FindStringSubmatch(cmdLine)

	// this usually requires root permissions for system processes
	filename, err := proc.ExeWithContext(ctx)
	switch {
	case err == nil:
		// in case the binary has been removed / updated meanwhile it shows up as "".../path/bin (deleted)""
		// %> ls -la /proc/857375/exe
		// lrwxrwxrwx 1 user group 0 Oct 11 20:40 /proc/857375/exe -> '/usr/bin/ssh (deleted)'
		filename = strings.TrimSuffix(filename, " (deleted)")
		exe = filepath.Base(filename)
	case colonMatch != nil:
		// cmdline may look like this: sshd: /usr/sbin/sshd -D [listener] 0 of 10-100 startups
		exe = colonMatch[1]
		filename = exe
	default:
		cmd, err2 := proc.CmdlineSliceWithContext(ctx)
		if err2 == nil && len(cmd) >= 1 {
			filename = cmd[0]
			exe = filepath.Base(filename)
		}
	}

	if exe == "" {
		name, err2 := proc.NameWithContext(ctx)
		if err2 != nil {
			log.Debugf("check_process: name error: %s", err2.Error())
		} else {
			exe = fmt.Sprintf("[%s]", name)
		}
	}

	return exe, filename
}

// returns the cache folder, ex.: used for https includes
func (snc *Agent) getCacheFolder() string {
	cacheDir := os.Getenv("CACHE_DIRECTORY")
	if cacheDir != "" {
		return cacheDir
	}

	cacheDir, ok := snc.config.Section("/paths").GetString("cache-path")
	if cacheDir == "" || !ok {
		cacheDir = os.TempDir()
	}

	uid := os.Geteuid()
	if uid == -1 {
		// usually on windows, so take the user name and make it a sha256
		userNameSHA, err := getCurrentUserHASH()
		if err != nil {
			cacheDir = filepath.Join(cacheDir, "snclient")
		} else {
			cacheDir = filepath.Join(cacheDir, fmt.Sprintf("snclient-%s", userNameSHA))
		}
	} else {
		cacheDir = filepath.Join(cacheDir, fmt.Sprintf("snclient-%d", uid))
	}

	if err := os.MkdirAll(cacheDir, DefaultCacheFolderPermissions); err != nil {
		log.Fatalf("failed to create cache folder: %s: %s", cacheDir, err.Error())
	}

	// check owner of cache folder and make sure it belongs to the current user
	if uid != -1 {
		if err := snc.checkFileOwner(cacheDir); err != nil {
			log.Fatalf("%s", err.Error())
		}
	}

	return cacheDir
}
