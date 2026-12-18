// Copyright 2017 The Bazel Authors. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//    http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package ibazel

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/bazelbuild/bazel-watcher/internal/bazel"
	"github.com/bazelbuild/bazel-watcher/internal/ibazel/command"
	"github.com/bazelbuild/bazel-watcher/internal/ibazel/fswatcher"
	"github.com/bazelbuild/bazel-watcher/internal/ibazel/fswatcher/common"
	"github.com/bazelbuild/bazel-watcher/internal/ibazel/lifecycle_hooks"
	"github.com/bazelbuild/bazel-watcher/internal/ibazel/live_reload"
	"github.com/bazelbuild/bazel-watcher/internal/ibazel/log"
	"github.com/bazelbuild/bazel-watcher/internal/ibazel/output_runner"
	"github.com/bazelbuild/bazel-watcher/internal/ibazel/profiler"
	"github.com/bazelbuild/bazel-watcher/internal/ibazel/workspace"
	"github.com/bazelbuild/bazel-watcher/third_party/bazel/master/src/main/protobuf/blaze_query"
)

var osExit = os.Exit
var bazelNew = bazel.New
var commandDefaultCommand = command.DefaultCommand
var commandNotifyCommand = command.NotifyCommand
var exitMessages = map[os.Signal]string{
	syscall.SIGINT:  "Subprocess killed from getting SIGINT (trigger SIGINT again to stop ibazel)",
	syscall.SIGTERM: "Subprocess killed from getting SIGTERM",
	syscall.SIGHUP:  "Subprocess killed from getting SIGHUP",
}

type State string
type executionMode int
type runnableCommand func(...string) (*bytes.Buffer, error)

const (
	DEBOUNCE_QUERY State = "DEBOUNCE_QUERY"
	QUERY          State = "QUERY"
	WAIT           State = "WAIT"
	DEBOUNCE_RUN   State = "DEBOUNCE_RUN"
	RUN            State = "RUN"
	QUIT           State = "QUIT"
)

const (
	defaultExecution executionMode = iota
	defaultStartupExecution
	notificationStartupExecution
	notificationExecution
)

const sourceQuery = "kind('source file', deps(set(%s)))"
const targetQuery = "deps(set(%s))"
const buildQuery = "buildfiles(set(%s))"

type IBazel struct {
	debounceDuration time.Duration

	cmd         command.Command
	args        []string
	bazelArgs   []string
	startupArgs []string

	sigs           chan os.Signal // Signals channel for the current process
	interruptCount int

	workspaceFinder workspace.Workspace

	buildFileWatcher  common.Watcher
	sourceFileWatcher common.Watcher

	filesWatched map[common.Watcher]map[string]struct{} // Inner map is a surrogate for a set
	dirsWatched  map[common.Watcher]map[string]struct{}
	newDirs      map[string]struct{} // Created source directories, watched even before they contain inputs
	newPaths     map[string]struct{} // Paths created in source directories since the last query

	// The pending query was triggered only by newPaths, so rebuild only if it
	// finds different files to watch.
	queryForNewPaths bool

	lifecycleListeners []Lifecycle
	pendingChanges     []command.Change
	executionMode      executionMode

	state State
}

func New(version string) (*IBazel, error) {
	i := &IBazel{}
	err := i.setup()
	if err != nil {
		return nil, err
	}

	i.debounceDuration = 100 * time.Millisecond
	i.filesWatched = map[common.Watcher]map[string]struct{}{}
	i.dirsWatched = map[common.Watcher]map[string]struct{}{}
	i.newDirs = map[string]struct{}{}
	i.newPaths = map[string]struct{}{}
	i.workspaceFinder = &workspace.MainWorkspace{}

	i.sigs = make(chan os.Signal, 1)
	signal.Notify(i.sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	liveReload := live_reload.New()
	profiler := profiler.New(version)
	outputRunner := output_runner.New()
	lifecycleHooks := lifecycle_hooks.New()

	liveReload.AddEventsListener(profiler)

	i.lifecycleListeners = []Lifecycle{
		liveReload,
		profiler,
		outputRunner,
		lifecycleHooks,
	}

	info, stderrBuffer, _ := i.getInfo()
	for _, l := range i.lifecycleListeners {
		l.Initialize(&info, stderrBuffer)
	}

	go func() {
		for {
			i.handleSignals()
		}
	}()

	return i, nil
}

func (i *IBazel) handleSignals() {
	// Got an OS signal (SIGINT, SIGTERM, SIGHUP).
	sig := <-i.sigs

	if i.cmd == nil || !i.cmd.IsSubprocessRunning() {
		osExit(3)
		return
	}

	switch sig {
	case syscall.SIGINT:
		i.interruptCount++
		switch {
		case i.interruptCount > 2:
			log.NewLine()
			log.Fatal("Exiting from getting SIGINT 3 times")
			osExit(3)
		case i.interruptCount > 1:
			i.cmd.Kill()
		default:
			go func() {
				i.cmd.Terminate()
				log.NewLine()
				log.Log(exitMessages[sig])
			}()
		}
	case syscall.SIGTERM, syscall.SIGHUP:
		go func() {
			i.cmd.Terminate()
			log.NewLine()
			log.Log(exitMessages[sig])
			osExit(3)
		}()
	default:
		log.Fatal("Got a signal that wasn't handled. Please file a bug against bazel-watcher that describes how you did this. This is a big problem.")
	}
}

func (i *IBazel) newBazel() bazel.Bazel {
	b := bazelNew()
	b.SetStartupArgs(i.startupArgs)
	b.SetArguments(i.bazelArgs)
	return b
}

func (i *IBazel) SetBazelArgs(args []string) {
	i.bazelArgs = args
}

func (i *IBazel) SetStartupArgs(args []string) {
	i.startupArgs = args
}

func (i *IBazel) SetDebounceDuration(debounceDuration time.Duration) {
	i.debounceDuration = debounceDuration
}

func (i *IBazel) Cleanup() {
	i.buildFileWatcher.Close()
	i.sourceFileWatcher.Close()
	for _, l := range i.lifecycleListeners {
		l.Cleanup()
	}
}

func (i *IBazel) targetDecider(target string, rule *blaze_query.Rule) {
	for _, l := range i.lifecycleListeners {
		// TODO: Use a target-to-file mapping to decide which listeners receive
		// future events. Watch queries currently return the union of files for all
		// requested targets and discard that ownership information.
		l.TargetDecider(rule)
	}
}

func (i *IBazel) changeDetected(targets []string, changeType string, change string) {
	pendingChange := command.Change{Path: change, Kind: changeType}
	seen := false
	for _, existing := range i.pendingChanges {
		if existing == pendingChange {
			seen = true
			break
		}
	}
	if !seen {
		i.pendingChanges = append(i.pendingChanges, pendingChange)
	}
	for _, l := range i.lifecycleListeners {
		l.ChangeDetected(targets, changeType, change)
	}
}

func (i *IBazel) beforeCommand(targets []string, command string) {
	for _, l := range i.lifecycleListeners {
		l.BeforeCommand(targets, command)
	}
}

func (i *IBazel) afterCommand(targets []string, command string, success bool, output *bytes.Buffer) {
	for _, l := range i.lifecycleListeners {
		l.AfterCommand(targets, command, success, output)
	}
}

func (i *IBazel) setup() error {
	var err error

	// Even though we are going to recreate this when the query happens, create
	// the pointer we will use to refer to the watchers right now.
	i.buildFileWatcher, err = fswatcher.NewWatcher()
	if err != nil {
		return err
	}

	i.sourceFileWatcher, err = fswatcher.NewWatcher()
	if err != nil {
		return err
	}

	return nil
}

// Run the specified target (singular) in the IBazel loop.
func (i *IBazel) Run(target string, args []string) error {
	i.args = args
	i.prepareRun(target)
	return i.loop("run", i.run, []string{target})
}

// Build the specified targets in the IBazel loop.
func (i *IBazel) Build(targets ...string) error {
	i.state = QUERY
	return i.loop("build", i.build, targets)
}

// Test the specified targets in the IBazel loop.
func (i *IBazel) Test(targets ...string) error {
	i.state = QUERY
	return i.loop("test", i.test, targets)
}

// Get code coverage for the specified targets in the IBazel loop.
func (i *IBazel) Coverage(targets ...string) error {
	i.state = QUERY
	return i.loop("coverage", i.test, targets)
}

func (i *IBazel) loop(command string, commandToRun runnableCommand, targets []string) error {
	joinedTargets := strings.Join(targets, " ")

	for {
		i.iteration(command, commandToRun, targets, joinedTargets)
	}
}

// fsnotify also triggers for file stat and read operations. Explicitly filter the modifying events
// to avoid triggering builds on file accesses (e.g. due to your IDE checking modified status).
const modifyingEvents = common.Write | common.Create | common.Rename | common.Remove

func (i *IBazel) iteration(commandName string, commandToRun runnableCommand, targets []string, joinedTargets string) {
	switch i.state {
	case WAIT:
		select {
		case e := <-i.sourceFileWatcher.Events():
			if i.noteNewPath(e) {
				i.queryForNewPaths = true
				i.state = DEBOUNCE_QUERY
			} else if _, ok := i.filesWatched[i.sourceFileWatcher][e.Name]; ok && e.Op&modifyingEvents != 0 {
				log.Logf("Changed: %q. Rebuilding...", e.Name)
				i.changeDetected(targets, "source", e.Name)
				i.state = DEBOUNCE_RUN
			}
		case e := <-i.buildFileWatcher.Events():
			if _, ok := i.filesWatched[i.buildFileWatcher][e.Name]; ok && e.Op&modifyingEvents != 0 {
				log.Logf("Build graph changed: %q. Requerying...", e.Name)
				i.changeDetected(targets, "graph", e.Name)
				i.state = DEBOUNCE_QUERY
			}
		}
	case DEBOUNCE_QUERY:
		select {
		case e := <-i.buildFileWatcher.Events():
			if _, ok := i.filesWatched[i.buildFileWatcher][e.Name]; ok && e.Op&modifyingEvents != 0 {
				i.changeDetected(targets, "graph", e.Name)
				i.queryForNewPaths = false
			}
			i.state = DEBOUNCE_QUERY
		case e := <-i.sourceFileWatcher.Events():
			if _, ok := i.filesWatched[i.sourceFileWatcher][e.Name]; ok && e.Op&modifyingEvents != 0 {
				i.changeDetected(targets, "source", e.Name)
				i.queryForNewPaths = false
			} else {
				i.noteNewPath(e)
			}
		case <-time.After(i.debounceDuration):
			i.state = QUERY
		}
	case QUERY:
		if i.queryForNewPaths {
			created := i.existingNewPath()
			if created == "" {
				i.queryForNewPaths = false
				i.newPaths = map[string]struct{}{}
				i.state = WAIT
				break
			}
			log.Logf("Created: %q. Requerying...", created)
		}

		// Query for which files to watch.
		log.Logf("Querying for files to watch...")
		oldBuildFiles := i.filesWatched[i.buildFileWatcher]
		oldSourceFiles := i.filesWatched[i.sourceFileWatcher]
		queryFailed := false

		toWatchBuildFiles, err := i.queryForBuildFiles(joinedTargets)
		if err != nil {
			log.Errorf("Error querying for build files: %v", err)
			queryFailed = true
		} else {
			i.watchFiles(toWatchBuildFiles, i.buildFileWatcher)
		}

		toWatchSourceFiles, err := i.queryForSourceFiles(joinedTargets)
		if err != nil {
			log.Errorf("Error querying for source files: %v", err)
			queryFailed = true
		} else {
			i.watchFiles(toWatchSourceFiles, i.sourceFileWatcher)
		}

		i.newPaths = map[string]struct{}{}
		i.state = RUN
		if i.queryForNewPaths {
			i.queryForNewPaths = false
			newSourceFiles := i.filesWatched[i.sourceFileWatcher]
			if !queryFailed && sameKeys(oldBuildFiles, i.filesWatched[i.buildFileWatcher]) && sameKeys(oldSourceFiles, newSourceFiles) {
				log.Logf("No inputs changed.")
				i.state = WAIT
				break
			}
			var added []string
			for path := range newSourceFiles {
				if _, ok := oldSourceFiles[path]; !ok {
					added = append(added, path)
				}
			}
			sort.Strings(added)
			for _, path := range added {
				i.changeDetected(targets, "source", path)
			}
			if len(added) == 0 {
				i.changeDetected(targets, "graph", "")
			}
		}
	case DEBOUNCE_RUN:
		select {
		case e := <-i.sourceFileWatcher.Events():
			i.state = DEBOUNCE_RUN
			if i.noteNewPath(e) {
				i.state = DEBOUNCE_QUERY
			} else if _, ok := i.filesWatched[i.sourceFileWatcher][e.Name]; ok && e.Op&modifyingEvents != 0 {
				i.changeDetected(targets, "source", e.Name)
			}
		case <-time.After(i.debounceDuration):
			i.state = RUN
		}
	case RUN:
		log.Logf("%s %s", strings.Title(verb(commandName)), joinedTargets)
		i.beforeCommand(targets, commandName)
		outputBuffer, err := commandToRun(targets...)
		i.interruptCount = 0
		i.afterCommand(targets, commandName, err == nil, outputBuffer)
		i.pendingChanges = nil
		switch i.executionMode {
		case notificationStartupExecution:
			// Notification-mode targets stay alive across builds, so start them before
			// watch discovery. A full catch-up build closes the unwatched startup window.
			i.executionMode = notificationExecution
			i.pendingChanges = []command.Change{{Kind: "graph"}}
			i.state = QUERY
		default:
			i.state = WAIT
		}
	}
}

func verb(s string) string {
	switch s {
	case "run":
		return "running"
	default:
		return fmt.Sprintf("%sing", s)
	}
}

func (i *IBazel) build(targets ...string) (*bytes.Buffer, error) {
	b := i.newBazel()

	b.Cancel()
	b.WriteToStderr(true)
	b.WriteToStdout(true)
	outputBuffer, err := b.Build(targets...)
	if err != nil {
		log.Errorf("Build error: %v", err)
		return outputBuffer, err
	}
	return outputBuffer, nil
}

func (i *IBazel) test(targets ...string) (*bytes.Buffer, error) {
	b := i.newBazel()

	// Query the provided target patterns to construct a composite list
	// Make a set that represents all the found rules.
	targetRules := map[string]struct{}{}
	for _, target := range targets {
		rule, err := i.queryRule(target)
		if err != nil {
			log.Errorf("Error: %v", err)
		}
		targetRules[rule.GetName()] = struct{}{}
	}

	if len(targetRules) == 1 {
		setStream := true
		for _, arg := range b.Args() {
			if strings.HasPrefix(arg, "--test_output=") {
				setStream = false
			}
		}
		if setStream {
			log.Log("Found a single target test. Streaming results. You can override this by explicitly passing --test_output=summary")
			b.SetArguments(append([]string{"--test_output=streamed"}, b.Args()...))
		}
	}

	b.Cancel()
	b.WriteToStderr(true)
	b.WriteToStdout(true)
	outputBuffer, err := b.Test(targets...)
	if err != nil {
		log.Errorf("Build error: %v", err)
		return outputBuffer, err
	}
	return outputBuffer, err
}

func contains(l []string, e string) bool {
	for _, i := range l {
		if i == e {
			return true
		}
	}
	return false
}

func (i *IBazel) setupRun(target string) command.Command {
	rule, err := i.queryRule(target)
	if err != nil {
		log.Errorf("Error: %v", err)
	}

	i.targetDecider(target, rule)

	commandNotify := false
	structuredNotify := false
	for _, attr := range rule.Attribute {
		if *attr.Name == "tags" && *attr.Type == blaze_query.Attribute_STRING_LIST {
			if contains(attr.StringListValue, "ibazel_notify_changes") {
				commandNotify = true
			}
			if contains(attr.StringListValue, "ibazel_notify_changes_v1") {
				structuredNotify = true
			}
		}
	}

	if commandNotify {
		i.executionMode = notificationStartupExecution
		log.Logf("Launching with notifications")
		return commandNotifyCommand(i.startupArgs, i.bazelArgs, target, i.args, structuredNotify)
	} else {
		i.executionMode = defaultStartupExecution
		return commandDefaultCommand(i.startupArgs, i.bazelArgs, target, i.args)
	}
}

func (i *IBazel) prepareRun(target string) {
	i.cmd = i.setupRun(target)
	switch i.executionMode {
	case notificationStartupExecution:
		i.state = RUN
	default:
		i.state = QUERY
	}
}

func (i *IBazel) run(targets ...string) (*bytes.Buffer, error) {
	if i.cmd == nil {
		i.cmd = i.setupRun(targets[0])
	}

	switch i.executionMode {
	case defaultStartupExecution, notificationStartupExecution:
		outputBuffer, err := i.cmd.Start()
		if err != nil {
			log.Errorf("Run start failed %v", err)
		} else if i.executionMode == defaultStartupExecution {
			i.executionMode = defaultExecution
		}
		return outputBuffer, err
	default:
		log.Logf("Notifying of changes")
		outputBuffer := i.cmd.NotifyOfChanges(i.pendingChanges)
		return outputBuffer, nil
	}
}

func (i *IBazel) queryRule(rule string) (*blaze_query.Rule, error) {
	b := i.newBazel()

	b.WriteToStderr(false)
	b.WriteToStdout(false)

	res, err := b.CQuery(i.cQueryArgs(rule)...)
	if err != nil {
		log.Errorf("Error running Bazel %v", err)
		osExit(4)
	}

	for _, target := range res.Results {
		switch *target.Target.Type {
		case blaze_query.Target_RULE:
			return target.Target.Rule, nil
		}
	}

	return nil, errors.New("No information available")
}

func (i *IBazel) getInfo() (map[string]string, *bytes.Buffer, error) {
	b := i.newBazel()

	res, stderrBuffer, err := b.Info()
	if err != nil {
		log.Errorf("Error getting Bazel info %v", err)
		return nil, nil, err
	}

	return res, stderrBuffer, nil
}

func (i *IBazel) dumpRootRepoMapping() (map[string]string, *bytes.Buffer, error) {
	b := i.newBazel()

	res, stderr, err := b.DumpRepoMapping("")
	if err != nil {
		log.Errorf("Error dumping Bazel repo mapping: %v", err)
		return nil, nil, err
	}

	return res, stderr, nil
}

func (i *IBazel) queryForSourceFiles(targets string) ([]string, error) {
	b := i.newBazel()

	res, err := b.CQuery(i.cQueryArgs(fmt.Sprintf(sourceQuery, targets))...)
	if err != nil {
		log.Errorf("Bazel cquery failed: %v", err)
		return nil, err
	}

	labels := make([]string, 0, len(res.Results))
	for _, target := range res.Results {
		switch *target.Target.Type {
		case blaze_query.Target_SOURCE_FILE:
			label := target.Target.SourceFile.GetName()
			labels = append(labels, label)
		default:
			log.Errorf("%v\n", target)
		}
	}

	return i.labelsToWatch(labels)
}

func (i *IBazel) queryForBuildFiles(targets string) ([]string, error) {
	b := i.newBazel()

	targetRes, err := b.CQuery(i.cQueryArgs(fmt.Sprintf(targetQuery, targets))...)
	if err != nil {
		log.Errorf("Bazel target query failed: %v", err)
		return nil, err
	}

	localRepositories, err := i.realLocalRepositoryPaths()
	if err != nil {
		return nil, err
	}
	quotedBuildTargets := make([]string, 0, len(targetRes.Results))
	for _, configuredTarget := range targetRes.Results {
		target := configuredTarget.GetTarget()
		if *target.Type == blaze_query.Target_RULE {
			label := target.GetRule().GetName()
			if strings.HasPrefix(label, "@") {
				repo, _ := parseTarget(label)
				if _, ok := localRepositories[repo]; !ok {
					continue
				}
			}
			if strings.HasPrefix(label, "//external/") || strings.HasPrefix(label, "//external:") {
				continue
			}
			// Build targets may contain characters that shells don't like.
			// Quote them to guarantee the correct behavior.
			quotedBuildTargets = append(quotedBuildTargets, fmt.Sprintf("%q", label))
		}
	}

	f, err := os.CreateTemp("", "query")
	if err != nil {
		return nil, fmt.Errorf("failed to create query file: %w", err)
	}
	defer func() {
		f.Close()
		os.Remove(f.Name())
	}()
	_, err = f.WriteString(fmt.Sprintf(buildQuery, strings.Join(quotedBuildTargets, " ")))
	if err != nil {
		return nil, fmt.Errorf("failed to write query file: %w", err)
	}

	res, err := b.Query(i.queryArgs(fmt.Sprintf("--query_file=%s", f.Name()))...)
	if err != nil {
		log.Errorf("Bazel query failed: %v", err)
		return nil, err
	}

	labels := make([]string, 0, len(res.GetTarget()))
	for _, target := range res.GetTarget() {
		switch *target.Type {
		case blaze_query.Target_SOURCE_FILE:
			label := target.GetSourceFile().GetName()
			labels = append(labels, label)
		default:
			log.Errorf("%v\n", target)
		}
	}

	return i.labelsToWatch(labels)
}

func (i *IBazel) watchFiles(toWatch []string, watcher common.Watcher) {
	filesWatched := map[string]struct{}{}
	uniqueDirectories := map[string]struct{}{}

	for _, file := range toWatch {
		path, err := filepath.EvalSymlinks(file)
		if err != nil {
			log.Errorf("Error evaluating symbolic links for source file: %v", err)
			continue
		}

		if _, err := os.Stat(path); !os.IsNotExist(err) {
			filesWatched[path] = struct{}{}
		}

		parentDirectory, _ := filepath.Split(path)
		// Add a watch to the file's parent directory, we might already have this dir in our set but thats OK
		uniqueDirectories[parentDirectory] = struct{}{}
	}

	if watcher == i.sourceFileWatcher {
		for dir := range i.newDirs {
			if _, err := os.Stat(dir); err != nil {
				delete(i.newDirs, dir)
			} else {
				uniqueDirectories[dir] = struct{}{}
			}
		}
	}

	watchList := keys(uniqueDirectories)
	err := watcher.UpdateAll(watchList)
	if err != nil {
		log.Errorf("Error(s) updating watch list:\n %v", err)
	}

	if len(filesWatched) == 0 {
		log.Errorf("Didn't find any files to watch for")
	}

	i.filesWatched[watcher] = filesWatched
	i.dirsWatched[watcher] = uniqueDirectories
}

const maxNewDirs = 1000

// noteNewPath records a file or directory created directly inside a watched
// source directory, so the next query can check whether Bazel uses it, and
// reports whether that query is needed. Created directories are watched so files
// created in them later are noticed too. Directory keys keep the trailing
// separator from filepath.Split so UpdateAll diffs against the same strings it
// was given.
func (i *IBazel) noteNewPath(e common.Event) bool {
	if e.Op&common.Create == 0 {
		return false
	}
	if _, ok := i.filesWatched[i.sourceFileWatcher][e.Name]; ok {
		return false
	}
	dirs := i.dirsWatched[i.sourceFileWatcher]
	parent, name := filepath.Split(e.Name)
	if _, ok := dirs[parent]; !ok || isEditorTempFile(name) {
		return false
	}
	info, err := os.Lstat(e.Name)
	if err != nil {
		return false
	}
	if !info.IsDir() {
		i.newPaths[e.Name] = struct{}{}
		return true
	}

	var newDirs []string
	walkSourceTree(e.Name, func(path string, d fs.DirEntry) error {
		if d.IsDir() {
			newDirs = append(newDirs, path+string(filepath.Separator))
		}
		if len(newDirs) > maxNewDirs {
			return fs.SkipAll
		}
		return nil
	})
	if len(newDirs) > maxNewDirs {
		i.newPaths[e.Name] = struct{}{}
		return true
	}
	for _, d := range newDirs {
		i.newDirs[d] = struct{}{}
		dirs[d] = struct{}{}
	}
	if err := i.sourceFileWatcher.UpdateAll(keys(dirs)); err != nil {
		log.Errorf("Error(s) updating watch list:\n %v", err)
	}

	// Files created before the new directories were watched produce no events.
	hasFiles := false
	walkSourceTree(e.Name, func(path string, d fs.DirEntry) error {
		if !d.IsDir() {
			hasFiles = true
			return fs.SkipAll
		}
		return nil
	})
	if hasFiles {
		i.newPaths[e.Name] = struct{}{}
	}
	return hasFiles
}

func (i *IBazel) existingNewPath() string {
	paths := keys(i.newPaths)
	sort.Strings(paths)
	for _, path := range paths {
		if _, err := os.Lstat(path); err == nil {
			return path
		}
	}
	return ""
}

func walkSourceTree(root string, fn func(path string, d fs.DirEntry) error) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path != root && isEditorTempFile(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		return fn(path, d)
	})
}

func isEditorTempFile(name string) bool {
	return strings.HasPrefix(name, ".") ||
		strings.HasSuffix(name, "~") ||
		(len(name) > 1 && strings.HasPrefix(name, "#") && strings.HasSuffix(name, "#")) ||
		strings.Contains(name, "___jb_")
}

func (i *IBazel) labelsToWatch(labels []string) ([]string, error) {
	localRepositories, err := i.realLocalRepositoryPaths()
	if err != nil {
		return nil, err
	}

	workspacePath, err := i.workspaceFinder.FindWorkspace()
	if err != nil {
		log.Errorf("Error finding workspace: %v", err)
		return nil, err
	}

	toWatch := make([]string, 0, len(labels))
	for _, label := range labels {
		if strings.HasPrefix(label, "@") {
			repo, target := parseTarget(label)
			if realPath, ok := localRepositories[repo]; ok {
				label = strings.Replace(target, ":", string(filepath.Separator), 1)
				toWatch = append(toWatch, filepath.Join(realPath, label))
			}
			continue
		}
		if strings.HasPrefix(label, "//external/") || strings.HasPrefix(label, "//external:") {
			continue
		}

		label = strings.Replace(strings.TrimPrefix(label, "//"), ":", string(filepath.Separator), 1)
		toWatch = append(toWatch, filepath.Join(workspacePath, label))
	}

	return toWatch, nil
}

func (i *IBazel) queryArgs(args ...string) []string {
	queryArgs := append([]string(nil), args...)

	for _, arg := range i.bazelArgs {
		// List of args that should be passed to bazel query/cquery.
		if strings.HasPrefix(arg, "--override_repository=") {
			queryArgs = append(queryArgs, arg)
		}
	}

	return queryArgs
}

func (i *IBazel) cQueryArgs(args ...string) []string {
	// Unlike query, cquery can be affected by the majority of command line option.
	cQueryArgs := append([]string(nil), args...)
	cQueryArgs = append(cQueryArgs, i.bazelArgs...)
	return cQueryArgs
}

func parseTarget(label string) (repo string, target string) {
	parts := strings.Split(strings.TrimPrefix(label, "@"), "//")
	return parts[0], parts[1]
}

func sameKeys(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func keys(m map[string]struct{}) []string {
	keys := make([]string, len(m))
	i := 0
	for k := range m {
		keys[i] = k
		i++
	}
	return keys
}
