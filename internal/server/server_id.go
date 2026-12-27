package server

import (
	"errors"
	"os"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// hostname can be replaced in tests.
var hostname = os.Hostname

// serverID returns the ID that marks the instances of this server. It is empty if nothing
// can tell the database at path from a copy. Only a failure of the database is an error.
func serverID(s *store.Store, path string, log *logging.Logger) (string, error) {
	host, err := hostname()
	if err == nil && host == "" {
		err = errors.New("the host has no name")
	}
	file := ""
	if err == nil {
		file, err = store.DatabaseFile(path, nil)
	}
	if err != nil {
		log.Warn().Err(err).Msg("This server has no ID, so arvm cannot tell its instances from those of other servers")
		return "", nil
	}
	return s.EnsureServerID(host, file)
}
