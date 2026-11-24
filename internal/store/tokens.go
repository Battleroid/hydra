package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// TokenPrefix starts every token this server mints, so they are greppable in
// logs and recognisable by secret scanners.
const TokenPrefix = "hyd_"

// TokenInfo is a token's public record (mirrors web.Token without importing web).
type TokenInfo struct {
	ID        string
	Name      string
	Prefix    string
	CreatedAt time.Time
	LastUsed  *time.Time
	FromEnv   bool
}

// TokenService mints and checks API tokens. Tokens from the environment
// (HYDRA_API_TOKENS) are accepted alongside stored ones but never listed with
// their plaintext and cannot be revoked.
type TokenService struct {
	s   *Store
	env []envToken

	mu      sync.Mutex
	touched map[string]time.Time // id -> last persisted use, to throttle writes
}

type envToken struct {
	id   string
	hash [32]byte
}

// NewTokenService builds the service; envTokens are plaintexts.
func NewTokenService(s *Store, envTokens []string) *TokenService {
	ts := &TokenService{s: s, touched: map[string]time.Time{}}
	for i, p := range envTokens {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		ts.env = append(ts.env, envToken{id: "env-" + itoa(i+1), hash: sha256.Sum256([]byte(p))})
	}
	return ts
}

// List returns env tokens (redacted) then stored ones.
func (ts *TokenService) List(ctx context.Context) ([]TokenInfo, error) {
	var out []TokenInfo
	for _, e := range ts.env {
		out = append(out, TokenInfo{ID: e.id, Name: "HYDRA_API_TOKENS", Prefix: "env", FromEnv: true})
	}
	rows, err := ts.s.Tokens(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out = append(out, TokenInfo{ID: r.ID, Name: r.Name, Prefix: r.Prefix, CreatedAt: r.CreatedAt, LastUsed: r.LastUsed})
	}
	return out, nil
}

// Create mints a token and returns its plaintext once.
func (ts *TokenService) Create(ctx context.Context, name string) (string, TokenInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "token"
	}
	if len(name) > 80 {
		name = name[:80]
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", TokenInfo{}, err
	}
	plain := TokenPrefix + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(buf))
	idb := make([]byte, 8)
	_, _ = rand.Read(idb)
	sum := sha256.Sum256([]byte(plain))
	row := TokenRow{
		ID: hex.EncodeToString(idb), Name: name, Prefix: plain[:len(TokenPrefix)+6],
		Hash: hex.EncodeToString(sum[:]), CreatedAt: time.Now().UTC(),
	}
	if err := ts.s.PutToken(ctx, row); err != nil {
		return "", TokenInfo{}, err
	}
	return plain, TokenInfo{ID: row.ID, Name: row.Name, Prefix: row.Prefix, CreatedAt: row.CreatedAt}, nil
}

// Revoke deletes a stored token. Env tokens cannot be revoked here.
func (ts *TokenService) Revoke(ctx context.Context, id string) error {
	if strings.HasPrefix(id, "env-") {
		return core.ErrInvalid
	}
	return ts.s.DeleteToken(ctx, id)
}

// Check returns the token for a plaintext, or core.ErrNotFound.
func (ts *TokenService) Check(ctx context.Context, plain string) (TokenInfo, error) {
	plain = strings.TrimSpace(plain)
	if plain == "" || len(plain) > 256 {
		return TokenInfo{}, core.ErrNotFound
	}
	sum := sha256.Sum256([]byte(plain))
	for _, e := range ts.env {
		if subtle.ConstantTimeCompare(sum[:], e.hash[:]) == 1 {
			return TokenInfo{ID: e.id, Name: "HYDRA_API_TOKENS", Prefix: "env", FromEnv: true}, nil
		}
	}
	// The hash is a uniformly random lookup key; an indexed equality match
	// on it leaks nothing useful about the plaintext.
	row, err := ts.s.TokenByHash(ctx, hex.EncodeToString(sum[:]))
	if err != nil {
		return TokenInfo{}, err
	}
	now := time.Now().UTC()
	ts.mu.Lock()
	last := ts.touched[row.ID]
	stale := now.Sub(last) > time.Minute
	if stale {
		ts.touched[row.ID] = now
	}
	ts.mu.Unlock()
	if stale {
		_ = ts.s.TouchToken(ctx, row.ID, now)
		row.LastUsed = &now
	}
	return TokenInfo{ID: row.ID, Name: row.Name, Prefix: row.Prefix, CreatedAt: row.CreatedAt, LastUsed: row.LastUsed}, nil
}

func itoa(i int) string {
	const digits = "0123456789"
	if i < 10 {
		return digits[i : i+1]
	}
	return itoa(i/10) + digits[i%10:i%10+1]
}
