package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
)

// SettingServerID is the key of the server's ID, with the host and the database that it
// was made for, as JSON.
const SettingServerID = "server_id"

// serverID is the value of SettingServerID. Host and file tell a copied database from the
// original. They are quoted with strconv.Quote, since JSON cannot hold bytes that are not
// valid UTF-8.
type serverID struct {
	ID   string `json:"id"`
	Host string `json:"host"`
	File string `json:"file"`
}

var serverIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// EnsureServerID returns the ID for a host and database file. It stores a new one if
// there is none, or if it was made for others.
func (s *Store) EnsureServerID(host, file string) (string, error) {
	id, err := s.ServerID(host, file)
	if err != nil || id != "" {
		return id, err
	}
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("failed to make a server ID: %w", err)
	}
	id = hex.EncodeToString(random)
	value, err := json.Marshal(serverID{ID: id, Host: strconv.Quote(host), File: strconv.Quote(file)})
	if err != nil {
		return "", err
	}
	if err := s.SetSetting(SettingServerID, string(value)); err != nil {
		return "", fmt.Errorf("failed to store the server ID: %w", err)
	}
	return id, nil
}

// ServerID is like EnsureServerID, but returns "" instead of storing a new one.
func (s *Store) ServerID(host, file string) (string, error) {
	value, found, err := s.GetSetting(SettingServerID)
	if err != nil {
		return "", fmt.Errorf("failed to read the server ID: %w", err)
	}
	var stored serverID
	if !found || json.Unmarshal([]byte(value), &stored) != nil {
		return "", nil
	}
	if stored.Host != strconv.Quote(host) || stored.File != strconv.Quote(file) || !serverIDPattern.MatchString(stored.ID) {
		return "", nil
	}
	return stored.ID, nil
}
