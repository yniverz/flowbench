package server

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yniverz/flowbench/internal/comfy"
	"github.com/yniverz/flowbench/internal/store"
)

const testKey = "k3y"

func newTestServer(t *testing.T, dataDir string) (*Server, http.Handler) {
	t.Helper()
	st, err := store.Open(dataDir, "", store.UserIDFor("boss@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	c, _ := comfy.New("http://127.0.0.1:1") // never reached in these tests
	s := New(Config{Title: "t", ProxyKey: testKey, UserHeader: "X-NetBird-User",
		Admins: map[string]bool{"boss@example.com": true}}, c, st)
	return s, s.Handler()
}

func call(t *testing.T, h http.Handler, method, path, user string, body io.Reader, ctype string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("X-Flowbench-Key", testKey)
	req.Header.Set("X-Flowbench", "1")
	if user != "" {
		req.Header.Set("X-NetBird-User", user)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func pngBytes(t *testing.T, c color.Color) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for x := 0; x < 8; x++ {
		for y := 0; y < 8; y++ {
			img.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func upload(t *testing.T, h http.Handler, user string, data []byte) string {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "photo.png")
	fw.Write(data)
	mw.Close()
	rec := call(t, h, "POST", "/api/library", user, &buf, mw.FormDataContentType())
	if rec.Code != 200 {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	var res struct {
		Added []store.Image `json:"added"`
	}
	json.Unmarshal(rec.Body.Bytes(), &res)
	if len(res.Added) != 1 {
		t.Fatalf("upload result %s", rec.Body)
	}
	return res.Added[0].ID
}

func TestUsersArePrivate(t *testing.T) {
	_, h := newTestServer(t, t.TempDir())
	same := pngBytes(t, color.RGBA{200, 10, 10, 255})
	idA := upload(t, h, "alice@example.com", same)
	idB := upload(t, h, "Bob@Example.com", same) // same photo, other user

	// each sees only their own library
	for user, want := range map[string]string{"alice@example.com": idA, "bob@example.com": idB} {
		rec := call(t, h, "GET", "/api/library", user, nil, "")
		var lib []store.Image
		json.Unmarshal(rec.Body.Bytes(), &lib)
		if len(lib) != 1 || lib[0].ID != want {
			t.Fatalf("%s library: %s", user, rec.Body)
		}
	}
	// a third user sees nothing and cannot fetch someone else's file, even knowing its id
	if rec := call(t, h, "GET", "/api/library", "carol@example.com", nil, ""); strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("carol library: %s", rec.Body)
	}
	if rec := call(t, h, "GET", "/files/library/"+idA, "carol@example.com", nil, ""); rec.Code != 404 {
		t.Fatalf("carol fetched alice's image: %d", rec.Code)
	}
	if rec := call(t, h, "GET", "/files/library/"+idA, "alice@example.com", nil, ""); rec.Code != 200 {
		t.Fatalf("alice cannot fetch her image: %d", rec.Code)
	}
}

func TestAdminOnlyAndSignIn(t *testing.T) {
	s, h := newTestServer(t, t.TempDir())
	wf := `{"1": {"class_type": "SaveImage", "inputs": {"filename_prefix": "x"}}}`
	form := func() (io.Reader, string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		mw.WriteField("text", wf)
		mw.WriteField("name", "w.json")
		mw.Close()
		return &buf, mw.FormDataContentType()
	}
	body, ct := form()
	if rec := call(t, h, "POST", "/api/workflows", "alice@example.com", body, ct); rec.Code != 403 {
		t.Fatalf("non-admin imported a workflow: %d", rec.Code)
	}
	body, ct = form()
	if rec := call(t, h, "POST", "/api/workflows", "BOSS@example.com", body, ct); rec.Code != 200 {
		t.Fatalf("admin import: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, "GET", "/api/users", "alice@example.com", nil, ""); rec.Code != 403 {
		t.Fatalf("non-admin listed users: %d", rec.Code)
	}
	// no identity → 401; identity without the proxy key → 403
	if rec := call(t, h, "GET", "/api/runs", "", nil, ""); rec.Code != 401 {
		t.Fatalf("anonymous: %d", rec.Code)
	}
	req := httptest.NewRequest("GET", "/api/runs", nil)
	req.Header.Set("X-NetBird-User", "boss@example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("spoofed identity without proxy key: %d", rec.Code)
	}
	// admins can promote others, not themselves; env admins cannot be demoted
	call(t, h, "GET", "/api/me", "alice@example.com", nil, "")
	aliceID := store.UserIDFor("alice@example.com")
	if rec := call(t, h, "PATCH", "/api/users/"+aliceID, "boss@example.com", strings.NewReader(`{"admin":true}`), "application/json"); rec.Code != 200 {
		t.Fatalf("promote: %d %s", rec.Code, rec.Body)
	}
	if !s.isAdmin(aliceID) {
		t.Fatal("alice should be admin now")
	}
	bossID := store.UserIDFor("boss@example.com")
	if rec := call(t, h, "PATCH", "/api/users/"+bossID, "alice@example.com", strings.NewReader(`{"admin":false}`), "application/json"); rec.Code != 400 {
		t.Fatalf("demoting an env admin should fail: %d", rec.Code)
	}
	// the users list holds metadata only
	rec = call(t, h, "GET", "/api/users", "boss@example.com", nil, "")
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "values") || strings.Contains(rec.Body.String(), "prompt") {
		t.Fatalf("users list: %d %s", rec.Code, rec.Body)
	}
}

func TestMigrationToFirstAdmin(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "library"), 0o755)
	os.MkdirAll(filepath.Join(dir, "runs"), 0o755)
	os.WriteFile(filepath.Join(dir, "library", "x.json"), []byte(`{"id":"0123456789abcdef","name":"old.png","ext":"png"}`), 0o644)
	newTestServer(t, dir)
	moved := filepath.Join(dir, "users", store.UserIDFor("boss@example.com"), "library", "x.json")
	if _, err := os.Stat(moved); err != nil {
		t.Fatalf("old library not moved to the first admin: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "library")); !os.IsNotExist(err) {
		t.Fatal("old library folder still there")
	}
}
