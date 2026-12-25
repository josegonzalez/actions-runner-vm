package store

import (
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func setupTokenStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func createToken(t *testing.T, s *Store, scopes ...string) (*Token, string) {
	t.Helper()
	token, secret, err := s.CreateToken("ci", scopes, 0)
	if err != nil {
		t.Fatalf("Failed to create token: %v", err)
	}
	return token, secret
}

func TestCreateToken(t *testing.T) {
	s := setupTokenStore(t)
	token, secret := createToken(t, s, ScopeRead, ScopeWrite)

	// 32 random bytes as hex
	if !strings.HasPrefix(secret, "arvm_") || len(secret) != len("arvm_")+64 {
		t.Errorf("Unexpected token format, length %d", len(secret))
	}
	if _, other := createToken(t, s, ScopeRead); other == secret {
		t.Error("Expected tokens to differ")
	}

	found, err := s.FindToken(secret)
	if err != nil {
		t.Fatal(err)
	}
	if found == nil {
		t.Fatal("Expected to find the token")
	}
	if found.ID != token.ID || found.Name != "ci" || !reflect.DeepEqual(found.Scopes, []string{ScopeRead, ScopeWrite}) {
		t.Errorf("Expected the created token, got %+v", found)
	}
}

func TestCreateToken_StoresOnlyHash(t *testing.T) {
	s := setupTokenStore(t)
	_, secret := createToken(t, s, ScopeRead)

	var row, hash string
	if err := s.db.QueryRow("SELECT id || name || token_hash || scopes, token_hash FROM api_tokens").Scan(&row, &hash); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(row, strings.TrimPrefix(secret, "arvm_")) {
		t.Error("Expected the token not to be stored")
	}

	// The hash from a leaked database is not a token.
	found, err := s.FindToken(hash)
	if err != nil {
		t.Fatal(err)
	}
	if found != nil {
		t.Error("Expected the hash not to be accepted as a token")
	}
}

func TestCreateToken_InvalidScopes(t *testing.T) {
	s := setupTokenStore(t)
	for _, scopes := range [][]string{nil, {}, {""}, {"root"}, {ScopeRead, "root"}, {"READ"}} {
		if _, _, err := s.CreateToken("ci", scopes, 0); !errors.Is(err, ErrInvalidScopes) {
			t.Errorf("Expected ErrInvalidScopes for %q, got %v", scopes, err)
		}
	}

	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM api_tokens").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("Expected no tokens, got %d", count)
	}
}

func TestCreateToken_Lifetime(t *testing.T) {
	// The longest one ends in the year 2300 or later, not in the past.
	for _, lifetime := range []time.Duration{0, time.Minute, 7 * 24 * time.Hour, math.MaxInt64} {
		t.Run(lifetime.String(), func(t *testing.T) {
			s := setupTokenStore(t)
			created, secret, err := s.CreateToken("ci", []string{ScopeRead}, lifetime)
			if err != nil {
				t.Fatal(err)
			}
			if found, err := s.FindToken(secret); err != nil || found == nil {
				t.Errorf("Expected the token to work, got %v, %v", found, err)
			}
			tokens, err := s.ListTokens()
			if err != nil || len(tokens) != 1 {
				t.Fatalf("Expected one token, got %v, %v", tokens, err)
			}
			for _, token := range []*Token{created, tokens[0]} {
				if token.ExpiresAt.Valid != (lifetime > 0) || token.Expired() {
					t.Fatalf("Unexpected end %+v", token.ExpiresAt)
				}
				if lifetime == 0 {
					continue
				}
				_, offset := token.ExpiresAt.Time.Zone()
				if want := token.CreatedAt.Add(lifetime); !token.ExpiresAt.Time.Equal(want) || offset != 0 {
					t.Errorf("Expected the end %s in UTC, got %s", want, token.ExpiresAt.Time)
				}
			}
		})
	}

	s := setupTokenStore(t)
	if _, _, err := s.CreateToken("ci", []string{ScopeRead}, -time.Hour); !errors.Is(err, ErrInvalidLifetime) {
		t.Errorf("Expected ErrInvalidLifetime, got %v", err)
	}
	if tokens, err := s.ListTokens(); err != nil || len(tokens) != 0 {
		t.Errorf("Expected no token, got %v, %v", tokens, err)
	}
}

func TestToken_Allows(t *testing.T) {
	tests := []struct {
		scopes []string
		read   bool
		write  bool
		admin  bool
	}{
		{[]string{ScopeRead}, true, false, false},
		{[]string{ScopeWrite}, true, true, false},
		{[]string{ScopeAdmin}, true, true, true},
		{[]string{ScopeRead, ScopeAdmin}, true, true, true},
		{[]string{""}, false, false, false},
		{[]string{"root"}, false, false, false},
	}
	for _, tt := range tests {
		token := &Token{Scopes: tt.scopes}
		for scope, want := range map[string]bool{ScopeRead: tt.read, ScopeWrite: tt.write, ScopeAdmin: tt.admin, "root": false} {
			if got := token.Allows(scope); got != want {
				t.Errorf("Expected %v to allow %q = %v, got %v", tt.scopes, scope, want, got)
			}
		}
	}
}

func TestRevokeToken(t *testing.T) {
	s := setupTokenStore(t)
	token, secret := createToken(t, s, ScopeRead)
	_, otherSecret := createToken(t, s, ScopeRead)

	if found, err := s.RevokeToken("unknown"); err != nil || found {
		t.Errorf("Expected an unknown token not to be found, got %v, %v", found, err)
	}
	// Revoking a token again is not an error.
	for range 2 {
		if found, err := s.RevokeToken(token.ID); err != nil || !found {
			t.Fatalf("Expected the token to be revoked, got %v, %v", found, err)
		}
	}

	if found, err := s.FindToken(secret); err != nil || found != nil {
		t.Errorf("Expected a revoked token to be rejected, got %v, %v", found, err)
	}
	if found, err := s.FindToken(otherSecret); err != nil || found == nil {
		t.Errorf("Expected the other token to work, got %v, %v", found, err)
	}
}

func TestFindToken_Expiry(t *testing.T) {
	s := setupTokenStore(t)
	token, secret := createToken(t, s, ScopeRead)

	// The time zone must not matter.
	zone := time.FixedZone("test", -5*60*60)
	tests := []struct {
		name    string
		expires time.Time
		valid   bool
	}{
		{"future", time.Now().Add(time.Minute).In(zone), true},
		{"past", time.Now().Add(-time.Minute).In(zone), false},
		{"a second ago", time.Now().Add(-time.Second).UTC(), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := s.db.Exec("UPDATE api_tokens SET expires_at = ? WHERE id = ?", tt.expires, token.ID); err != nil {
				t.Fatal(err)
			}
			found, err := s.FindToken(secret)
			if err != nil {
				t.Fatal(err)
			}
			if (found != nil) != tt.valid {
				t.Errorf("Expected valid=%v, got %v", tt.valid, found)
			}
			tokens, err := s.ListTokens()
			if err != nil || len(tokens) != 1 || tokens[0].Expired() == tt.valid {
				t.Errorf("Expected the listed token to have expired=%v, got %+v, %v", !tt.valid, tokens, err)
			}
		})
	}
}

func TestFindToken_ExactEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	synctest.Test(t, func(t *testing.T) {
		s, err := New(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		_, secret, err := s.CreateToken("ci", []string{ScopeRead}, 7*24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(7*24*time.Hour - time.Nanosecond)
		if found, err := s.FindToken(secret); err != nil || found == nil {
			t.Errorf("Expected the token to work just before the end, got %v, %v", found, err)
		}
		time.Sleep(time.Nanosecond)
		if found, err := s.FindToken(secret); err != nil || found != nil {
			t.Errorf("Expected the token not to work at the end, got %v, %v", found, err)
		}
	})
}

func TestRecordTokenUse(t *testing.T) {
	s := setupTokenStore(t)
	token, secret := createToken(t, s, ScopeRead)

	use := func() time.Time {
		t.Helper()
		found, err := s.FindToken(secret)
		if err != nil || found == nil {
			t.Fatalf("Expected to find the token, got %v, %v", found, err)
		}
		if err := s.RecordTokenUse(found); err != nil {
			t.Fatal(err)
		}
		found, err = s.FindToken(secret)
		if err != nil {
			t.Fatal(err)
		}
		return found.LastUsedAt.Time
	}

	first := use()
	if time.Since(first) > time.Minute {
		t.Errorf("Expected the first use to be saved, got %s", first)
	}
	if second := use(); !second.Equal(first) {
		t.Errorf("Expected no write within a minute, got %s after %s", second, first)
	}

	old := time.Now().Add(-2 * time.Minute)
	if _, err := s.db.Exec("UPDATE api_tokens SET last_used_at = ? WHERE id = ?", old, token.ID); err != nil {
		t.Fatal(err)
	}
	if third := use(); !third.After(old) {
		t.Errorf("Expected a write after a minute, got %s", third)
	}
}

func TestListTokens(t *testing.T) {
	s := setupTokenStore(t)
	if tokens, err := s.ListTokens(); err != nil || len(tokens) != 0 {
		t.Fatalf("Expected no tokens, got %v, %v", tokens, err)
	}

	first, firstSecret := createToken(t, s, ScopeAdmin)
	second, _, err := s.CreateToken("", []string{ScopeRead, ScopeWrite}, 0)
	if err != nil {
		t.Fatal(err)
	}
	third, _ := createToken(t, s, ScopeRead)

	// The order must follow the time, whatever the time zone and the ID.
	zone := time.FixedZone("test", -5*60*60)
	created := time.Now().Add(-time.Hour).In(zone)
	expires := time.Now().Add(time.Hour).In(zone)
	if _, err := s.db.Exec("UPDATE api_tokens SET created_at = ?, expires_at = ? WHERE id = ?", created, expires, third.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeToken(second.ID); err != nil {
		t.Fatal(err)
	}
	found, err := s.FindToken(firstSecret)
	if err != nil || found == nil {
		t.Fatalf("Expected to find the token, got %v, %v", found, err)
	}
	if err := s.RecordTokenUse(found); err != nil {
		t.Fatal(err)
	}

	tokens, err := s.ListTokens()
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 3 {
		t.Fatalf("Expected 3 tokens, got %d", len(tokens))
	}
	if tokens[0].ID != third.ID || tokens[1].ID != first.ID || tokens[2].ID != second.ID {
		t.Errorf("Expected the oldest token first, got %s, %s, %s", tokens[0].ID, tokens[1].ID, tokens[2].ID)
	}

	if got := tokens[0]; !got.CreatedAt.Equal(created) || !got.ExpiresAt.Valid || !got.ExpiresAt.Time.Equal(expires) || got.LastUsedAt.Valid || got.Revoked {
		t.Errorf("Unexpected token %+v", got)
	}
	if got := tokens[1]; got.Name != "ci" || !reflect.DeepEqual(got.Scopes, []string{ScopeAdmin}) || !got.LastUsedAt.Valid || got.ExpiresAt.Valid || got.Revoked || time.Since(got.CreatedAt) > time.Minute {
		t.Errorf("Unexpected token %+v", got)
	}
	if got := tokens[2]; got.Name != "" || !reflect.DeepEqual(got.Scopes, []string{ScopeRead, ScopeWrite}) || !got.Revoked {
		t.Errorf("Unexpected token %+v", got)
	}
}
