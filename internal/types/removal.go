package types

// Removal is what a provider answers when it is asked to remove a runner that
// has no job.
type Removal string

const (
	// RemovalUnknown means that the provider has no such runner. It unregisters
	// after its job.
	RemovalUnknown Removal = "unknown"
	// RemovalDone means that the runner was removed, so it cannot get a job.
	RemovalDone Removal = "removed"
	// RemovalHasJob means that the runner was kept because it has a job.
	RemovalHasJob Removal = "has a job"
)

// Gone reports whether the provider no longer has the runner. The answer is
// empty if the provider gave none.
func (r Removal) Gone() bool { return r == RemovalDone || r == RemovalUnknown }
