package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Token scopes. Each one includes the scopes before it.
const (
	ScopeRead  = "read"
	ScopeWrite = "write"
	ScopeAdmin = "admin"
)

// scopeOrder lists the scopes from lowest to highest.
var scopeOrder = []string{ScopeRead, ScopeWrite, ScopeAdmin}

// ErrInvalidScopes is returned when a token is created with unknown scopes or
// without any.
var ErrInvalidScopes = errors.New("invalid scopes")

// ErrInvalidLifetime is returned when a token is created that would already
// have expired.
var ErrInvalidLifetime = errors.New("invalid lifetime")

const (
	// tokenPrefix makes a leaked token recognizable.
	tokenPrefix = "arvm_"
	tokenBytes  = 32

	// tokenUseInterval limits how often the last use of a token is saved.
	tokenUseInterval = time.Minute
)

// Token is an API token. The token itself is only known when it is created.
type Token struct {
	ID         string
	Name       string
	Scopes     []string
	CreatedAt  time.Time
	LastUsedAt sql.NullTime
	ExpiresAt  sql.NullTime
	Revoked    bool
}

// Allows reports whether the token has the scope, or a higher one.
func (t *Token) Allows(scope string) bool {
	need := slices.Index(scopeOrder, scope)
	if need < 0 {
		return false
	}
	return slices.ContainsFunc(t.Scopes, func(has string) bool {
		return slices.Index(scopeOrder, has) >= need
	})
}

// Expired reports whether the token no longer works because of its age.
func (t *Token) Expired() bool {
	return t.ExpiresAt.Valid && !time.Now().Before(t.ExpiresAt.Time)
}

// CreateToken saves a new API token and returns it along with its secret,
// which cannot be read again because only its hash is stored. The token expires
// after lifetime, or never if that is 0.
func (s *Store) CreateToken(name string, scopes []string, lifetime time.Duration) (*Token, string, error) {
	if len(scopes) == 0 {
		return nil, "", fmt.Errorf("%w: at least one is required", ErrInvalidScopes)
	}
	for _, scope := range scopes {
		if !slices.Contains(scopeOrder, scope) {
			return nil, "", fmt.Errorf("%w: %q is not one of %s", ErrInvalidScopes, scope, strings.Join(scopeOrder, ", "))
		}
	}

	if lifetime < 0 {
		return nil, "", fmt.Errorf("%w: %s is below zero", ErrInvalidLifetime, lifetime)
	}

	random := make([]byte, tokenBytes)
	if _, err := rand.Read(random); err != nil {
		return nil, "", fmt.Errorf("failed to generate token: %w", err)
	}
	secret := tokenPrefix + hex.EncodeToString(random)

	t := &Token{
		ID:        uuid.New().String(),
		Name:      name,
		Scopes:    scopes,
		CreatedAt: time.Now().UTC(),
	}
	if lifetime > 0 {
		// Round removes the monotonic clock, which can stop while the host sleeps.
		t.ExpiresAt = sql.NullTime{Time: t.CreatedAt.Round(0).Add(lifetime), Valid: true}
	}
	_, err := s.db.Exec(`
		INSERT INTO api_tokens (id, name, token_hash, scopes, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)
	`, t.ID, t.Name, hashToken(secret), strings.Join(t.Scopes, ","), t.CreatedAt, t.ExpiresAt)
	if err != nil {
		return nil, "", fmt.Errorf("failed to save token: %w", err)
	}
	return t, secret, nil
}

// FindToken returns the token with the given secret, or nil if it is unknown,
// revoked or expired.
func (s *Store) FindToken(secret string) (*Token, error) {
	t := &Token{}
	var name, scopes sql.NullString
	err := s.db.QueryRow(`
		SELECT id, name, scopes, created_at, last_used_at, expires_at
		FROM api_tokens WHERE token_hash = ? AND revoked = 0
	`, hashToken(secret)).Scan(&t.ID, &name, &scopes, &t.CreatedAt, &t.LastUsedAt, &t.ExpiresAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if t.Expired() {
		return nil, nil
	}
	t.Name = name.String
	t.Scopes = strings.Split(scopes.String, ",")
	return t, nil
}

// ListTokens returns every token, revoked and expired ones included, oldest
// first. Neither the tokens nor their hashes are read.
func (s *Store) ListTokens() ([]*Token, error) {
	rows, err := s.db.Query(`
		SELECT id, name, scopes, created_at, last_used_at, expires_at, revoked
		FROM api_tokens ORDER BY julianday(created_at), rowid
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tokens []*Token
	for rows.Next() {
		t := &Token{}
		var name, scopes sql.NullString
		if err := rows.Scan(&t.ID, &name, &scopes, &t.CreatedAt, &t.LastUsedAt, &t.ExpiresAt, &t.Revoked); err != nil {
			return nil, err
		}
		t.Name = name.String
		t.Scopes = strings.Split(scopes.String, ",")
		tokens = append(tokens, t)
	}
	return tokens, rows.Err()
}

// RecordTokenUse saves that the token was just used. It does nothing if the
// saved time is recent, so that most requests do not write to the database.
func (s *Store) RecordTokenUse(t *Token) error {
	now := time.Now().UTC()
	if t.LastUsedAt.Valid && now.Sub(t.LastUsedAt.Time) < tokenUseInterval {
		return nil
	}
	_, err := s.db.Exec("UPDATE api_tokens SET last_used_at = ? WHERE id = ?", now, t.ID)
	return err
}

// RevokeToken makes a token unusable. It reports whether the token exists.
func (s *Store) RevokeToken(id string) (bool, error) {
	result, err := s.db.Exec("UPDATE api_tokens SET revoked = 1 WHERE id = ?", id)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

// hashToken does not need a salt or a slow hash, since tokens are random.
func hashToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
