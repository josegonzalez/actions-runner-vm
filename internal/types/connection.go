package types

// Connection is what a provider says about the connection of a runner.
type Connection string

const (
	// ConnectionUnknown means that the answer does not say whether the runner is
	// connected, for example since the provider has no such runner.
	ConnectionUnknown Connection = "unknown"
	// ConnectionOnline means that the runner is connected.
	ConnectionOnline Connection = "online"
	// ConnectionOffline means that the runner is not connected and has no job.
	ConnectionOffline Connection = "offline"
)
