package cron

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/robfig/cron/v3"

	"github.com/cto-up/cron-lib/pkg/db"
	"github.com/cto-up/cron-lib/pkg/db/repository"
)

// Job defines the interface that all scheduled jobs must implement
type Job interface {
	Name() string

	// Lock returns a unique identifier for the job
	Lock() string

	// TenantID returns the tenant ID for the job
	TenantID() string

	// Schedule returns the cron schedule for the job (e.g., "0 * * * * *" for every minute)
	Schedule() string

	// Run executes the job and returns an error if it fails
	Run(ctx context.Context) error

	// NextRunTime returns when this job should run next (optional)
	// This is used for tracking in the cron_jobs table
	NextRunTime() time.Time

	// IsLongRunning returns true if this job typically runs longer than 5 minutes
	// This enables heartbeat updates during execution
	IsLongRunning() bool
}

type JobManager struct {
	cron          *cron.Cron
	jobs          []Job
	entryIDs      map[string]cron.EntryID // Map job identifiers to cron entry IDs
	mutex         sync.Mutex              // Protect concurrent access to jobs and entryIDs
	context       context.Context
	store         *db.Store
	instanceID    string        // Unique identifier for this application instance
	isRunning     bool          // Track if scheduler is running
	cleanupTicker *time.Ticker  // For periodic cleanup
	stopCleanup   chan struct{} // Signal to stop cleanup routine
}

// Singleton instance and mutex for thread-safe initialization
var (
	instance     *JobManager
	instanceOnce sync.Once
	instanceMu   sync.Mutex
)

// InitJobManager initializes the singleton JobManager instance
func InitJobManager(ctx context.Context, connPool *pgxpool.Pool) *JobManager {
	instanceMu.Lock()
	defer instanceMu.Unlock()

	instanceOnce.Do(func() {
		instance = newJobManager(ctx, connPool)
		log.Printf("JobManager singleton initialized with instance ID: %s", instance.instanceID)
	})

	return instance
}

// newJobManager creates a new JobManager instance (private constructor)
func newJobManager(ctx context.Context, connPool *pgxpool.Pool) *JobManager {
	instanceID := uuid.New().String() // Generate a unique ID for this instance
	return &JobManager{
		cron:       cron.New(cron.WithSeconds()),
		jobs:       []Job{},
		entryIDs:   make(map[string]cron.EntryID),
		context:    ctx,
		store:      db.NewStore(connPool),
		instanceID: instanceID,
		isRunning:  false,
	}
}

// scheduleParser is the parser cron.WithSeconds installs, so a schedule
// validated here is exactly one AddFunc accepts.
var scheduleParser = cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

const (
	// MaxNameChars is the width of cron_job_audit_logs.job_name: past it the job runs
	// and loses its log.
	MaxNameChars = 128
	// MinInterval is the shortest time between two runs.
	MinInterval = 5 * time.Second
)

// ErrNameTooLong is a job whose log could not be written.
var ErrNameTooLong = errors.New("cron job name too long")

func checkName(name string) error {
	if n := utf8.RuneCountInString(name); n > MaxNameChars {
		return fmt.Errorf("%w: %q is %d characters; the limit is %d. Shorten what the job's Name() returns",
			ErrNameTooLong, name, n, MaxNameChars)
	}
	return nil
}

// CheckSchedule refuses a schedule the cron parser rejects, or one that runs
// more often than MinInterval.
func CheckSchedule(schedule string) error {
	parsed, err := scheduleParser.Parse(schedule)
	if err != nil {
		return fmt.Errorf("invalid cron schedule %q: %w", schedule, err)
	}
	// Enough runs to cross every second a schedule can name, minute after minute.
	const sampled = 120
	last := parsed.Next(time.Now())
	for range sampled {
		next := parsed.Next(last)
		if next.IsZero() {
			break
		}
		if gap := next.Sub(last); gap < MinInterval {
			return fmt.Errorf("cron schedule %q runs %s apart; the shortest interval is %s. Write a slower schedule", schedule, gap, MinInterval)
		}
		last = next
	}
	return nil
}

// RegisterJob adds a job to the job manager. A failure is logged and recorded
// on the job's cron_registered_jobs row; use Register to receive it as an error.
// It panics on a name over MaxNameChars, so the app does not start with one.
func (jm *JobManager) RegisterJob(job Job) {
	if err := jm.Register(job); err != nil {
		if errors.Is(err, ErrNameTooLong) {
			panic(err)
		}
		log.Printf("Error registering job: %v", err)
	}
}

// Register adds a job to the job manager. A name over MaxNameChars is refused
// and nothing is stored. A schedule CheckSchedule rejects is
// refused: the job is not scheduled, the reason is stored as registration_error
// on its cron_registered_jobs row, and it is returned. A failure to write that
// row is returned too, though a valid job is still scheduled.
func (jm *JobManager) Register(job Job) error {
	jm.mutex.Lock()
	defer jm.mutex.Unlock()

	jobName := job.Name()
	tenantID := job.TenantID()
	schedule := job.Schedule()

	if err := checkName(jobName); err != nil {
		return err
	}

	key := jobKey(jobName, tenantID)
	for _, existingJob := range jm.jobs {
		if jobKey(existingJob.Name(), existingJob.TenantID()) == key {
			log.Printf("Job %s for tenant %s already registered", jobName, tenantID)
			return nil
		}
	}

	var scheduleErr error
	if err := CheckSchedule(schedule); err != nil {
		scheduleErr = fmt.Errorf("job %s (tenant %s) not scheduled: %w", jobName, tenantID, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	params := repository.UpsertRegisteredJobParams{
		JobName:       jobName,
		Schedule:      schedule,
		IsLongRunning: job.IsLongRunning(),
		IsEnabled:     true, // only for a new row; an existing row keeps the admin's choice
		InstanceID:    jm.instanceID,
		TenantID:      tenantID,
	}
	if scheduleErr != nil {
		params.RegistrationError = pgtype.Text{String: scheduleErr.Error(), Valid: true}
	}

	var recordErr error
	if _, err := jm.store.UpsertRegisteredJob(ctx, params); err != nil {
		recordErr = fmt.Errorf("job %s (tenant %s): recording registration in cron_registered_jobs: %w", jobName, tenantID, err)
	}

	if scheduleErr != nil {
		return errors.Join(scheduleErr, recordErr)
	}

	jm.jobs = append(jm.jobs, job)

	if jm.isRunning {
		if err := jm.scheduleJob(job); err != nil {
			return errors.Join(err, recordErr)
		}
	}
	return recordErr
}

// scheduleJob adds a job to the cron scheduler
func (jm *JobManager) scheduleJob(job Job) error {
	entryID, err := jm.cron.AddFunc(job.Schedule(), func() {
		jm.executeJobWithLock(job)
	})
	if err != nil {
		return fmt.Errorf("job %s (tenant %s) not scheduled: %w", job.Name(), job.TenantID(), err)
	}

	key := jobKey(job.Name(), job.TenantID())
	jm.entryIDs[key] = entryID
	log.Printf("Job %s for tenant %s scheduled with ID %v", job.Name(), job.TenantID(), entryID)
	return nil
}

// jobEnabled reports the admin's is_enabled switch for the job. A job with no
// registered row (its registration write failed, or it predates the table) runs.
func (jm *JobManager) jobEnabled(ctx context.Context, job Job) (bool, error) {
	enabled, err := jm.store.GetRegisteredJobEnabled(ctx, repository.GetRegisteredJobEnabledParams{
		TenantID: job.TenantID(),
		JobName:  job.Name(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking whether job %s (tenant %s) is enabled: %w", job.Name(), job.TenantID(), err)
	}
	return enabled, nil
}

// UnregisterJob removes a job from the job manager
func (jm *JobManager) UnregisterJob(jobName string, tenantID string) {
	jm.mutex.Lock()
	defer jm.mutex.Unlock()

	key := jobKey(jobName, tenantID)

	// Remove from running cron if scheduler is active
	if jm.isRunning {
		if entryID, exists := jm.entryIDs[key]; exists {
			jm.cron.Remove(entryID)
			delete(jm.entryIDs, key)
			log.Printf("Removed job %s for tenant %s from running scheduler", jobName, tenantID)
		}
	}

	// Remove from jobs slice
	for i, job := range jm.jobs {
		if job.Name() == jobName && job.TenantID() == tenantID {
			jm.jobs = append(jm.jobs[:i], jm.jobs[i+1:]...)
			log.Printf("Unregistered job %s for tenant %s", jobName, tenantID)
			break
		}
	}

	// Remove job from database
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// We need to add a new query to delete a registered job
	err := jm.store.DeleteRegisteredJob(ctx, repository.DeleteRegisteredJobParams{
		JobName:  jobName,
		TenantID: tenantID,
	})

	if err != nil {
		log.Printf("Error removing job %s (tenant %s) from database: %v", jobName, tenantID, err)
		// Continue even if database removal fails
	} else {
		log.Printf("Removed job %s for tenant %s from database", jobName, tenantID)
	}
}

// StartScheduler starts the cron scheduler with concurrency control
func (jm *JobManager) StartScheduler() {
	jm.mutex.Lock()
	defer jm.mutex.Unlock()

	// Don't start if already running
	if jm.isRunning {
		log.Printf("Scheduler is already running")
		return
	}

	// Schedule all jobs
	for _, job := range jm.jobs {
		if err := jm.scheduleJob(job); err != nil {
			log.Printf("Error starting scheduler: %v", err)
		}
	}

	// Start the cron scheduler
	jm.cron.Start()
	jm.isRunning = true

	// **START CLEANUP ROUTINE HERE**
	jm.startCleanupRoutine()

	log.Printf("Scheduler started with %d jobs", len(jm.jobs))
}

// StopScheduler stops the cron scheduler
func (jm *JobManager) StopScheduler() {
	jm.mutex.Lock()
	defer jm.mutex.Unlock()

	if !jm.isRunning {
		return
	}

	// Stop the cleanup routine first
	jm.stopCleanupRoutine()

	// Stop the scheduler and wait for running jobs
	ctx := jm.cron.Stop()

	// Create a timeout for the shutdown
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Wait for either the jobs to complete or the timeout to expire
	select {
	case <-ctx.Done():
		log.Printf("All cron jobs completed gracefully")
	case <-timeoutCtx.Done():
		log.Printf("Warning: Cron job shutdown timed out after 30 seconds. Some jobs may not have completed.")
	}

	// Clear entry IDs as they're no longer valid
	jm.entryIDs = make(map[string]cron.EntryID)
	jm.isRunning = false
	log.Printf("Scheduler stopped")
}

// **NEW: Start the cleanup routine**
func (jm *JobManager) startCleanupRoutine() {
	// Run cleanup every 5 minutes
	jm.cleanupTicker = time.NewTicker(5 * time.Minute)

	go func() {
		// Run initial cleanup on startup
		jm.cleanupStaleJobs()

		for {
			select {
			case <-jm.cleanupTicker.C:
				jm.cleanupStaleJobs()
			case <-jm.stopCleanup:
				return
			case <-jm.context.Done():
				return
			}
		}
	}()

	log.Printf("Cleanup routine started")
}

// **NEW: Stop the cleanup routine**
func (jm *JobManager) stopCleanupRoutine() {
	if jm.cleanupTicker != nil {
		jm.cleanupTicker.Stop()
		close(jm.stopCleanup)
		jm.stopCleanup = make(chan struct{}) // Reset for next start
		log.Printf("Cleanup routine stopped")
	}
}

// **NEW: Cleanup stale jobs periodically**
func (jm *JobManager) cleanupStaleJobs() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Get unique tenant IDs from registered jobs
	tenantIDs := make(map[string]bool)
	jm.mutex.Lock()
	for _, job := range jm.jobs {
		tenantIDs[job.TenantID()] = true
	}
	jm.mutex.Unlock()

	// Clean up stale locks for each tenant
	totalCleaned := int64(0)
	for tenantID := range tenantIDs {
		result, err := jm.store.CleanupStaleLocks(ctx, tenantID)
		if err != nil {
			log.Printf("Error cleaning up stale locks for tenant %s: %v", tenantID, err)
			continue
		}

		if rowsAffected := result.RowsAffected(); rowsAffected > 0 {
			totalCleaned += rowsAffected
			log.Printf("Cleaned up %d stale job locks for tenant %s", rowsAffected, tenantID)
		}
	}

	if totalCleaned > 0 {
		log.Printf("Total stale locks cleaned up: %d", totalCleaned)
	}
}

// **NEW: Update job heartbeat for long-running jobs**
func (jm *JobManager) updateJobHeartbeat(jobID uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := jm.store.UpdateJobHeartbeat(ctx, repository.UpdateJobHeartbeatParams{
		JobID:      jobID,
		InstanceID: jm.instanceID,
	})
	if err != nil {
		log.Printf("Error updating job heartbeat for job %s: %v", jobID, err)
	}
}

// **NEW: Start heartbeat routine for long-running jobs**
func (jm *JobManager) startHeartbeat(jobID uuid.UUID, stopChan <-chan struct{}) {
	ticker := time.NewTicker(2 * time.Minute) // Update every 2 minutes
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			jm.updateJobHeartbeat(jobID)
		case <-stopChan:
			return
		case <-jm.context.Done():
			return
		}
	}
}

// executeJobWithLock handles the concurrency control logic
func (jm *JobManager) executeJobWithLock(job Job) {
	jobName := job.Name()
	lock := job.Lock()
	tenantID := job.TenantID()

	// Checked before the audit entry so a disabled job does not log a row per tick.
	enabledCtx, enabledCancel := context.WithTimeout(context.Background(), 5*time.Second)
	enabled, enabledErr := jm.jobEnabled(enabledCtx, job)
	enabledCancel()
	if enabledErr == nil && !enabled {
		log.Printf("Job %s for tenant %s is disabled; skipping this run", jobName, tenantID)
		return
	}

	// Generate a request ID for tracking this job execution
	requestID := uuid.New().String()

	// Create initial audit log entry
	auditCtx, auditCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer auditCancel()

	now := time.Now()
	scheduledTime := pgtype.Timestamp{Time: now, Valid: true}
	startTime := pgtype.Timestamp{Time: now, Valid: true}

	// Create audit log with "started" status
	auditParams := repository.CreateJobAuditLogParams{
		UserID:        "system",
		AppID:         jm.instanceID,
		RequestID:     requestID,
		JobName:       jobName,
		ScheduledTime: scheduledTime,
		StartTime:     startTime,
		Status:        "started",
		TenantID:      tenantID,
	}

	auditLog, err := jm.store.CreateJobAuditLog(auditCtx, auditParams)
	if err != nil {
		log.Printf("Error creating audit log for job %s (tenant %s): %v", jobName, tenantID, err)
		// Continue execution even if audit logging fails
	}

	if enabledErr != nil {
		log.Printf("Not running job %s (tenant %s): %v", jobName, tenantID, enabledErr)
		errorMsg := enabledErr.Error()
		jm.updateAuditLogStatus(auditLog.ID, "failed", nil, &errorMsg, tenantID)
		return
	}

	// Mutual exclusion across instances is the cron_jobs row lock below, not a
	// session-scoped pg advisory lock: every query here goes through the pool, so
	// an advisory lock taken on one connection is unreleasable from another.

	// Bounded to the lock acquisition alone — the post-run writes get their own
	// context so a job outliving this deadline can still record its outcome.
	lockCtx, lockCancel := context.WithTimeout(jm.context, 60*time.Second)
	defer lockCancel()

	// Try to acquire the job lock in the database
	nextRunTime := job.NextRunTime()

	// Acquire job lock in DB using sqlc
	acquireParams := repository.AcquireJobLockInDBParams{
		TenantID:    tenantID,
		Lock:        lock,
		JobName:     job.Name(),
		Now:         now,
		NextRunTime: nextRunTime,
		InstanceID:  jm.instanceID,
	}

	jobID, err := jm.store.AcquireJobLockInDB(lockCtx, acquireParams)
	if err != nil {
		// Check for "no rows" error which indicates the ON CONFLICT WHERE clause wasn't satisfied
		if pgx.ErrNoRows.Error() == err.Error() {
			log.Printf("Job %s for tenant %s is already locked by another instance", jobName, tenantID)
			errorMsg := "Job already locked in database"
			jm.updateAuditLogStatus(auditLog.ID, "skipped", nil, &errorMsg, tenantID)
		} else {
			log.Printf("Database error acquiring lock for job %s (tenant %s): %v", jobName, tenantID, err)
			errorMsg := err.Error()
			jm.updateAuditLogStatus(auditLog.ID, "failed", nil, &errorMsg, tenantID)
		}
		return
	}

	// Heartbeat every run, not only the ones declaring IsLongRunning: locked_at is
	// what the staleness window in AcquireJobLockInDB tests, so a job that is
	// usually quick but occasionally exceeds 10 minutes would otherwise have its
	// lease taken by a second instance and run concurrently with itself.
	heartbeatStop := make(chan struct{})
	go jm.startHeartbeat(jobID, heartbeatStop)
	defer close(heartbeatStop)

	// Add panic recovery to ensure job status is updated even if job panics
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Panic in job %s (tenant %s): %v", jobName, tenantID, r)

			// Update status to failed using sqlc
			updateCtx, updateCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer updateCancel()

			jm.finishJob(updateCtx, jobID, jobName, tenantID, true)

			// Update audit log with panic information
			errorMsg := fmt.Sprintf("Panic: %v", r)
			jm.updateAuditLogStatus(auditLog.ID, "failed", nil, &errorMsg, tenantID)
		}
	}()

	// Execute the job
	var output string
	var jobErr error

	jobErr = job.Run(jm.context)

	// The job has just outlived lockCtx if it ran longer than a minute, and
	// jm.context is cancelled on shutdown — either would leave the row stuck at
	// 'running' until the stale-lock sweep. Record the outcome on its own context.
	finishCtx, finishCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer finishCancel()

	if jobErr != nil {
		log.Printf("Error in job %s (tenant %s): %v", jobName, tenantID, jobErr)

		jm.finishJob(finishCtx, jobID, jobName, tenantID, true)

		// Update audit log with error information
		errorMsg := jobErr.Error()
		jm.updateAuditLogStatus(auditLog.ID, "failed", nil, &errorMsg, tenantID)
	} else {
		log.Printf("Job %s for tenant %s executed successfully", jobName, tenantID)

		jm.finishJob(finishCtx, jobID, jobName, tenantID, false)

		// Update audit log with success information
		output = "Job completed successfully"
		jm.updateAuditLogStatus(auditLog.ID, "completed", &output, nil, tenantID)
	}

	// Periodically clean up old completed tasks
	if jobName == "system.cleanup" || now.Minute() == 0 { // Run on the hour or with dedicated cleanup job
		_, err := jm.store.CleanupOldTasks(finishCtx, tenantID)
		if err != nil {
			log.Printf("Error cleaning up old tasks for tenant %s: %v", tenantID, err)
		}

		// Clean up stale locks
		result, err := jm.store.CleanupStaleLocks(finishCtx, tenantID)
		if err != nil {
			log.Printf("Error cleaning up stale locks for tenant %s: %v", tenantID, err)
		} else if rowsAffected := result.RowsAffected(); rowsAffected > 0 {
			log.Printf("Cleaned up %d stale job locks for tenant %s", rowsAffected, tenantID)
		}

		// Clean up stale registered jobs
		result, err = jm.store.CleanupStaleRegisteredJobs(finishCtx, tenantID)
		if err != nil {
			log.Printf("Error cleaning up stale registered jobs for tenant %s: %v", tenantID, err)
		} else if rowsAffected := result.RowsAffected(); rowsAffected > 0 {
			log.Printf("Cleaned up %d stale registered jobs for tenant %s", rowsAffected, tenantID)
		}
	}
}

// finishJob records the terminal status and releases the lease. The write is
// fenced on instance ID, so it is a no-op if this run overran the staleness
// window and another instance already took the job over. That is logged rather
// than swallowed: it means the job ran twice concurrently, which the heartbeat
// exists to prevent.
func (jm *JobManager) finishJob(ctx context.Context, jobID uuid.UUID, jobName, tenantID string, failed bool) {
	var tag pgconn.CommandTag
	var err error

	status := "completed"
	if failed {
		status = "failed"
		tag, err = jm.store.UpdateJobStatusToFailed(ctx, repository.UpdateJobStatusToFailedParams{
			JobID:      jobID,
			InstanceID: jm.instanceID,
		})
	} else {
		tag, err = jm.store.UpdateJobStatusToCompleted(ctx, repository.UpdateJobStatusToCompletedParams{
			JobID:      jobID,
			InstanceID: jm.instanceID,
		})
	}

	if err != nil {
		log.Printf("Error updating job %s (tenant %s) status to %s: %v", jobName, tenantID, status, err)
		return
	}

	if tag.RowsAffected() == 0 {
		log.Printf("Job %s (tenant %s) finished %s but had already lost its lease to another instance", jobName, tenantID, status)
	}
}

// updateAuditLogStatus updates the job audit log with the final status
func (jm *JobManager) updateAuditLogStatus(auditLogID uuid.UUID, status string, output *string, errorMsg *string, tenantID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	endTime := pgtype.Timestamp{Time: time.Now(), Valid: true}

	// Convert output to pgtype.Text
	var outputText pgtype.Text
	if output != nil {
		outputText = pgtype.Text{String: *output, Valid: true}
	}

	// Convert error to pgtype.Text
	var errorText pgtype.Text
	if errorMsg != nil {
		errorText = pgtype.Text{String: *errorMsg, Valid: true}
	}

	// Update the audit log
	updateParams := repository.UpdateJobAuditLogParams{
		ID:       auditLogID,
		EndTime:  endTime,
		Status:   status,
		Output:   outputText,
		Error:    errorText,
		TenantID: tenantID,
	}

	_, err := jm.store.UpdateJobAuditLog(ctx, updateParams)
	if err != nil {
		log.Printf("Error updating job audit log %s: %v", auditLogID, err)
	}
}

// jobKey creates a unique key for a job based on name and tenant
func jobKey(name, tenantID string) string {
	return fmt.Sprintf("%s:%s", tenantID, name)
}
