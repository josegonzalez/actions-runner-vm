// Package types contains shared types.
package types

// Job represents a job to be dispatched.
type Job struct {
	ID           int64
	GitHubJobID  int64
	GitHubRunID  int64
	Labels       []string
	Repository   string
	WorkflowName string
	JobName      string
	JITConfig    string
}

// JobDispatcher is an interface for dispatching jobs.
type JobDispatcher interface {
	Dispatch(job *Job)
	CompleteJob(jobID int64)
	GetActiveJobs() int
	GetQueueSize() int
}
