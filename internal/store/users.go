package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// LocalUserID is the only user when flowbench runs without an identity header (single-user mode).
const LocalUserID = "local"

// User is a known user. Users are created on their first request; their identity comes from the
// authenticating proxy (e.g. the email in X-NetBird-User), flowbench has no passwords.
type User struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Admin     bool      `json:"admin"` // set in flowbench (admins from FLOWBENCH_ADMINS are admins regardless)
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
}

// UserIDFor derives the stable id (and data folder name) of an identity.
func UserIDFor(identity string) string {
	sum := sha256.Sum256([]byte(NormalizeIdentity(identity)))
	return hex.EncodeToString(sum[:8])
}

// NormalizeIdentity lowercases and trims an identity (emails are case-insensitive).
func NormalizeIdentity(identity string) string { return strings.ToLower(strings.TrimSpace(identity)) }

// Registry is users.json.
type Registry struct {
	path  string
	mu    sync.Mutex
	users map[string]*User
}

func openRegistry(path string) (*Registry, error) {
	r := &Registry{path: path, users: map[string]*User{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	var list []*User
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, err
	}
	for _, u := range list {
		if ValidUserID(u.ID) {
			r.users[u.ID] = u
		}
	}
	return r, nil
}

func (r *Registry) saveLocked() error {
	list := make([]*User, 0, len(r.users))
	for _, u := range r.users {
		list = append(list, u)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].FirstSeen.Before(list[j].FirstSeen) })
	b, _ := json.MarshalIndent(list, "", "  ")
	return writeFileAtomic(r.path, b)
}

// Touch registers a user (first visit) or updates last-seen (at most once a minute) and returns a copy.
func (r *Registry) Touch(id, email string) (User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	u, ok := r.users[id]
	if !ok {
		u = &User{ID: id, Email: email, FirstSeen: now, LastSeen: now}
		r.users[id] = u
		return *u, r.saveLocked()
	}
	if now.Sub(u.LastSeen) > time.Minute || (email != "" && u.Email != email) {
		u.LastSeen = now
		if email != "" {
			u.Email = email
		}
		return *u, r.saveLocked()
	}
	return *u, nil
}

// Get returns a user.
func (r *Registry) Get(id string) (User, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[id]
	if !ok {
		return User{}, false
	}
	return *u, true
}

// List returns all users, oldest first.
func (r *Registry) List() []User {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]User, 0, len(r.users))
	for _, u := range r.users {
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FirstSeen.Before(out[j].FirstSeen) })
	return out
}

// SetAdmin changes the admin flag stored in flowbench.
func (r *Registry) SetAdmin(id string, admin bool) (User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	u.Admin = admin
	return *u, r.saveLocked()
}
