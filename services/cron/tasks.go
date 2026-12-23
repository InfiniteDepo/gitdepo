// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cron

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	system_model "forgejo.org/models/system"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/log"
	"forgejo.org/modules/process"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/translation"

	robfig "github.com/robfig/cron/v3"
)

var (
	lock     = sync.Mutex{}
	started  = false
	tasks    = []*Task{}
	tasksMap = map[string]*Task{}
)

// Task represents a Cron task
type Task struct {
	lock        sync.Mutex
	Name        string
	config      Config
	fun         func(context.Context, *user_model.User, Config) error
	Status      string
	LastMessage string
	LastDoer    string
	ExecTimes   int64
	// This stores the time of the last manual run of this task.
	LastRun time.Time
}

// DoRunAtStart returns if this task should run at the start
func (t *Task) DoRunAtStart() bool {
	return t.config.DoRunAtStart()
}

// IsEnabled returns if this task is enabled as cron task
func (t *Task) IsEnabled() bool {
	return t.config.IsEnabled()
}

// GetConfig will return a copy of the task's config
func (t *Task) GetConfig() Config {
	if reflect.TypeOf(t.config).Kind() == reflect.Pointer {
		// Pointer:
		return reflect.New(reflect.ValueOf(t.config).Elem().Type()).Interface().(Config)
	}
	// Not pointer:
	return reflect.New(reflect.TypeOf(t.config)).Elem().Interface().(Config)
}

// RunResult tells whether a run of a task started.
type RunResult int

const (
	// RunStarted means the run started.
	RunStarted RunResult = iota
	// RunBusy means the task is already running on this or another instance (or, for a scheduled run, another
	// instance has this tick).
	RunBusy
	// RunUnavailable means the run was not started: the lock service failed, maintenance mode is on or the run
	// couldn't be recorded.
	RunUnavailable
)

// Run runs the task on its schedule (and at start). With several instances, only the one that claims the tick runs
// it: the claim lasts most of the interval, so the instances whose scheduler fires a moment later (or at another
// phase of an "@every" schedule) skip it.
func (t *Task) Run() {
	if exec, _ := t.start(context.Background(), &user_model.User{
		ID:        -1,
		Name:      "(Cron)",
		LowerName: "(cron)",
	}, t.config, true); exec != nil {
		exec()
	}
}

// RunWithUser runs the task and returns when it is done. A run started by a user (ctx is their request) records them
// as the audit actor; scheduled runs record the system actor "cron:<task>". It doesn't run while the task runs on
// any instance.
func (t *Task) RunWithUser(ctx context.Context, doer *user_model.User, config Config) RunResult {
	exec, result := t.start(ctx, doer, config, false)
	if exec != nil {
		exec()
	}
	return result
}

// StartWithUser is RunWithUser, but returns once the run has its locks and runs it in the background.
func (t *Task) StartWithUser(ctx context.Context, doer *user_model.User, config Config) RunResult {
	exec, result := t.start(ctx, doer, config, false)
	if exec != nil {
		go exec()
	}
	return result
}

// cronTickMargin bounds how long before the next scheduled run a tick claim ends, so the next tick is always free.
var cronTickMargin = time.Minute

// tickEarly is how early a scheduler may fire and still count as the tick it fired for.
const tickEarly = 500 * time.Millisecond

// tickClaim is how long a scheduled run started at start keeps its tick: until shortly before the next run. A
// scheduler that fires a moment before its tick still gets the whole interval.
func tickClaim(schedule string, start time.Time) time.Duration {
	parse := robfig.ParseStandard
	if scheduleHasSeconds(schedule) {
		parse = robfig.NewParser(robfig.Second | robfig.Minute | robfig.Hour | robfig.Dom | robfig.Month | robfig.Dow | robfig.Descriptor).Parse
	}
	sched, err := parse(schedule)
	if err != nil {
		return 0
	}
	interval := sched.Next(start.Add(tickEarly)).Sub(start)
	if every, ok := sched.(robfig.ConstantDelaySchedule); ok {
		interval = every.Delay // its Next is rounded to whole seconds
	}
	return interval - min(interval/10, cronTickMargin)
}

// perInstance are the tasks that change only the state of their own process or disk, so every instance runs them.
var perInstance = map[string]bool{
	"reload_log_shipping":      true, // swaps this process's log writers
	"resync_all_sshkeys":       true, // rewrites this instance's authorized_keys
	"resync_all_sshprincipals": true, // rewrites this instance's authorized_principals
}

// tickClaims are the tick claims this instance holds, by task, released at shutdown so that a restarted instance
// runs the RUN_AT_START tasks.
var tickClaims sync.Map // name -> *tickClaimRelease

type tickClaimRelease struct {
	once    sync.Once
	release func()
}

// releaseTickClaims releases the tick claims of this instance.
func releaseTickClaims() {
	tickClaims.Range(func(_, claim any) bool {
		claim.(*tickClaimRelease).release()
		return true
	})
}

// claimRun takes the locks of a run on locker: for a scheduled run the tick ("cron_tick_<task>", held until the
// claim taken at the start of the run ends, or this instance shuts down), then the run itself ("cron_<task>", held
// while it runs). It returns RunBusy when another instance has the tick or the run and RunUnavailable when the lock
// service failed: the run is skipped, never run unlocked.
func (t *Task) claimRun(locker globallock.Locker, scheduled bool) (held context.Context, release func(), result RunResult) {
	ctx := graceful.GetManager().ShutdownContext()
	if perInstance[t.Name] {
		return ctx, func() {}, RunStarted
	}
	releaseTick := func() {}
	if scheduled {
		start := time.Now()
		deadline := start.Add(tickClaim(t.config.GetSchedule(), start))
		got, _, releaseClaim, err := locker.TryLock(ctx, "cron_tick_"+t.Name)
		if err != nil {
			log.Error("Skipping cron task %s: %v", t.Name, err)
			return nil, nil, RunUnavailable
		} else if !got {
			return nil, nil, RunBusy
		}
		claim := &tickClaimRelease{}
		claim.release = func() {
			claim.once.Do(func() {
				tickClaims.CompareAndDelete(t.Name, claim)
				releaseClaim()
			})
		}
		tickClaims.Store(t.Name, claim)
		releaseTick = func() {
			if wait := time.Until(deadline); wait > 0 {
				time.AfterFunc(wait, claim.release)
			} else {
				claim.release()
			}
		}
	}
	got, runCtx, releaseRun, err := locker.TryLock(ctx, "cron_"+t.Name)
	if err != nil || !got {
		releaseTick() // still running elsewhere since an earlier tick: this tick is skipped everywhere
		if err != nil {
			log.Error("Skipping cron task %s: %v", t.Name, err)
			return nil, nil, RunUnavailable
		}
		log.Debug("Skipping cron task %s: it runs on another instance", t.Name)
		return nil, nil, RunBusy
	}
	return runCtx, func() {
		releaseRun()
		releaseTick()
	}, RunStarted
}

// start takes the run's locks and returns the run to execute, or nil with the reason it doesn't run.
func (t *Task) start(ctx context.Context, doer *user_model.User, config Config, scheduled bool) (exec func(), result RunResult) {
	actor := audit_model.SystemActor("cron:" + t.Name)
	if requestActor := audit_model.ActorFromContext(ctx); requestActor != nil && doer != nil && doer.ID > 0 {
		run := *requestActor
		run.Task = t.Name
		actor = &run
	}
	// jobs that change data wait while maintenance mode is on, and run on their next schedule after it
	if setting.GetMaintenance(graceful.GetManager().ShutdownContext()).ReadOnly() {
		log.Info("Skipping cron task %s: maintenance mode is on", t.Name)
		return nil, RunUnavailable
	}
	if !taskStatusTable.StartIfNotRunning(t.Name) {
		return nil, RunBusy
	}
	// the run's locks across instances come before any bookkeeping, so an instance that skips the run writes none
	held, release, result := t.claimRun(globallock.DefaultLocker(), scheduled)
	if result != RunStarted {
		taskStatusTable.Stop(t.Name)
		return nil, result
	}
	if actor.Type == audit_model.ActorUser {
		// a run started by hand is recorded once it starts, and not run when it can't be recorded
		if err := audit_model.Record(audit_model.WithActor(ctx, actor), audit_model.Event{
			Action: "admin.cron.run", Result: audit_model.ResultSuccess, TargetType: "cron_task", TargetName: t.Name,
			Data: map[string]any{"name": t.Name},
		}); err != nil {
			log.Error("Not running cron task %s: audit: %v", t.Name, err)
			release()
			taskStatusTable.Stop(t.Name)
			return nil, RunUnavailable
		}
	}
	return func() {
		defer taskStatusTable.Stop(t.Name)
		defer release()
		t.exec(held, actor, doer, config)
	}, RunStarted
}

func (t *Task) exec(held context.Context, actor *audit_model.Actor, doer *user_model.User, config Config) {
	t.lock.Lock()
	if config == nil {
		config = t.config
	}
	t.ExecTimes++
	t.lock.Unlock()
	graceful.GetManager().RunWithShutdownContext(func(context.Context) {
		defer func() {
			if err := recover(); err != nil {
				// Recover a panic within the execution of the task.
				combinedErr := fmt.Errorf("%s\n%s", err, log.Stack(2))
				log.Error("PANIC whilst running task: %s Value: %v", t.Name, combinedErr)
			}
		}()
		// Store the time of this run, before the function is executed, so it
		// matches the behavior of what the cron library does.
		t.lock.Lock()
		t.LastRun = time.Now()
		t.lock.Unlock()

		pm := process.GetManager()
		doerName := ""
		if doer != nil && doer.ID != -1 {
			doerName = doer.Name
		}

		ctx, _, finished := pm.AddContext(audit_model.WithActor(held, actor), config.FormatMessage(translation.NewLocale("en-US"), t.Name, "process", doerName))
		defer finished()

		if err := t.fun(ctx, doer, config); err != nil {
			var message string
			var status string
			if db.IsErrCancelled(err) {
				status = "cancelled"
				message = err.(db.ErrCancelled).Message
			} else {
				status = "error"
				message = err.Error()
			}

			t.lock.Lock()
			t.LastMessage = message
			t.Status = status
			t.LastDoer = doerName
			t.lock.Unlock()

			if err := system_model.CreateNotice(ctx, system_model.NoticeTask, config.FormatMessage(translation.NewLocale("en-US"), t.Name, "cancelled", doerName, message)); err != nil {
				log.Error("CreateNotice: %v", err)
			}
			return
		}

		t.lock.Lock()
		t.Status = "finished"
		t.LastMessage = ""
		t.LastDoer = doerName
		t.lock.Unlock()

		if config.DoNoticeOnSuccess() {
			if err := system_model.CreateNotice(ctx, system_model.NoticeTask, config.FormatMessage(translation.NewLocale("en-US"), t.Name, "finished", doerName)); err != nil {
				log.Error("CreateNotice: %v", err)
			}
		}
	})
}

// GetTask gets the named task
func GetTask(name string) *Task {
	lock.Lock()
	defer lock.Unlock()
	log.Info("Getting %s in %v", name, tasksMap[name])

	return tasksMap[name]
}

// RegisterTask allows a task to be registered with the cron service
func RegisterTask(name string, config Config, fun func(context.Context, *user_model.User, Config) error) error {
	log.Debug("Registering task: %s", name)

	i18nKey := "admin.dashboard." + name
	if value := translation.NewLocale("en-US").TrString(i18nKey); value == i18nKey {
		return fmt.Errorf("translation is missing for task %q, please add translation for %q", name, i18nKey)
	}

	_, err := setting.GetCronSettings(name, config)
	if err != nil {
		log.Error("Unable to register cron task with name: %s Error: %v", name, err)
		return err
	}

	task := &Task{
		Name:   name,
		config: config,
		fun:    fun,
	}
	lock.Lock()
	locked := true
	defer func() {
		if locked {
			lock.Unlock()
		}
	}()
	if _, has := tasksMap[task.Name]; has {
		log.Error("A task with this name: %s has already been registered", name)
		return fmt.Errorf("duplicate task with name: %s", task.Name)
	}

	if config.IsEnabled() {
		// We cannot use the entry return as there is no way to lock it
		if err := addTaskToScheduler(task); err != nil {
			return err
		}
	}

	tasks = append(tasks, task)
	tasksMap[task.Name] = task
	if started && config.IsEnabled() && config.DoRunAtStart() {
		lock.Unlock()
		locked = false
		task.Run()
	}

	return nil
}

// RegisterTaskFatal will register a task but if there is an error log.Fatal
func RegisterTaskFatal(name string, config Config, fun func(context.Context, *user_model.User, Config) error) {
	if err := RegisterTask(name, config, fun); err != nil {
		log.Fatal("Unable to register cron task %s Error: %v", name, err)
	}
}

func addTaskToScheduler(task *Task) error {
	tags := []string{task.Name, task.config.GetSchedule()} // name and schedule can't be get from job, so we add them as tag
	if scheduleHasSeconds(task.config.GetSchedule()) {
		scheduler = scheduler.CronWithSeconds(task.config.GetSchedule())
	} else {
		scheduler = scheduler.Cron(task.config.GetSchedule())
	}
	if _, err := scheduler.Tag(tags...).Do(task.Run); err != nil {
		log.Error("Unable to register cron task with name: %s Error: %v", task.Name, err)
		return err
	}
	return nil
}

func scheduleHasSeconds(schedule string) bool {
	return len(strings.Fields(schedule)) >= 6
}

// DeletedBranchRestoreWindow tells how a deleted branch can be restored, from the deleted-branch cleanup as it is
// configured: restorable is false when the cleanup purges at once, and hours is the time a deleted branch stays
// restorable, 0 when the cleanup is switched off and it stays restorable until the repository is deleted.
func DeletedBranchRestoreWindow() (hours int, restorable bool) {
	lock.Lock()
	task := tasksMap["deleted_branches_cleanup"]
	lock.Unlock()
	cfg, ok := (*OlderThanConfig)(nil), false
	if task != nil {
		cfg, ok = task.config.(*OlderThanConfig)
	}
	if !ok {
		return 24, true // not registered (the cron service is not started): the default of the task
	}
	if !cfg.IsEnabled() {
		return 0, true
	}
	return int((cfg.OlderThan + time.Hour - 1) / time.Hour), cfg.OlderThan > 0
}
