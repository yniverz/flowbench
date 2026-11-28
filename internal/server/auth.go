package server

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/yniverz/flowbench/internal/store"
)

// identity is the signed-in user of a request.
//
// flowbench has no passwords: an authenticating reverse proxy in front of it (e.g. NetBird's SSO proxy) puts the
// user's identity into a header (Config.UserHeader, e.g. X-NetBird-User). That header is only trusted together with
// the proxy key (X-Flowbench-Key), which only the proxy knows – a browser reaching flowbench directly has neither.
// Without a UserHeader flowbench is single-user: everyone is the admin "local".
type identity struct {
	ID       string
	Email    string
	Admin    bool
	EnvAdmin bool // admin through FLOWBENCH_ADMINS (cannot be changed in the UI)
	Data     *store.UserData
}

type identityKey struct{}

func identityFrom(r *http.Request) *identity {
	id, _ := r.Context().Value(identityKey{}).(*identity)
	return id
}

// resolveIdentity works out the user of a request (nil = not signed in).
func (s *Server) resolveIdentity(r *http.Request) (*identity, error) {
	if s.cfg.UserHeader == "" {
		data, err := s.st.User(store.LocalUserID)
		if err != nil {
			return nil, err
		}
		return &identity{ID: store.LocalUserID, Admin: true, EnvAdmin: true, Data: data}, nil
	}
	email := store.NormalizeIdentity(r.Header.Get(s.cfg.UserHeader))
	if email == "" || len(email) > 254 || strings.ContainsAny(email, "\r\n") {
		return nil, nil
	}
	uid := store.UserIDFor(email)
	u, err := s.st.Users.Touch(uid, email)
	if err != nil {
		return nil, err
	}
	data, err := s.st.User(uid)
	if err != nil {
		return nil, err
	}
	env := s.cfg.Admins[email]
	return &identity{ID: uid, Email: email, Admin: env || u.Admin, EnvAdmin: env, Data: data}, nil
}

// isAdmin reports whether the user id is an admin right now (env list or flag in users.json).
func (s *Server) isAdmin(uid string) bool {
	if s.cfg.UserHeader == "" {
		return uid == store.LocalUserID
	}
	u, ok := s.st.Users.Get(uid)
	if !ok {
		return false
	}
	return u.Admin || s.cfg.Admins[store.NormalizeIdentity(u.Email)]
}

func (s *Server) checkProxyKey(r *http.Request) bool {
	if s.cfg.ProxyKey == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Flowbench-Key")), []byte(s.cfg.ProxyKey)) == 1
}

// withIdentity attaches the user to the request context, or answers 401.
func (s *Server) withIdentity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := s.resolveIdentity(r)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if id == nil {
			if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/files/") {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not signed in"})
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(notSignedInPage))
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
	})
}

// adminOnly wraps a handler that only admins may use.
func adminOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if id := identityFrom(r); id == nil || !id.Admin {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "only admins can do this"})
			return
		}
		h(w, r)
	}
}

const notSignedInPage = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="dark light"><title>Sign in required</title><link rel="stylesheet" href="/static/style.css"></head>
<body><main class="center-note" data-bg><div class="card note-card"><h1>Sign in required</h1>
<p class="muted">flowbench doesn't know who you are. Open it through its normal address, where you are asked to sign in.</p></div></main></body></html>`
