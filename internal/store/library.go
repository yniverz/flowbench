// Package store keeps flowbench's files: workflows, the image library and run history.
package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Image is one file in the library (uploaded or taken from a run): a picture or, since 0.7, an audio file.
type Image struct {
	ID     string    `json:"id"`
	Kind   string    `json:"kind"` // "image" or "audio"
	Name   string    `json:"name"`
	Set    string    `json:"set"`
	Ext    string    `json:"ext"`
	Size   int64     `json:"size"`
	Width  int       `json:"width"`
	Height int       `json:"height"`
	Added  time.Time `json:"added"`
	Source string    `json:"source,omitempty"` // "run:<id>" for generated images
}

// ErrNotFound is returned for unknown ids.
var ErrNotFound = errors.New("not found")

// Library stores images by content hash.
type Library struct {
	dir   string
	mu    sync.RWMutex
	items map[string]*Image
}

func openLibrary(dir string) (*Library, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	l := &Library{dir: dir, items: map[string]*Image{}}
	metas, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, p := range metas {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var im Image
		if json.Unmarshal(b, &im) == nil && im.ID != "" {
			if im.Kind == "" {
				im.Kind = "image" // entries from before audio support
			}
			l.items[im.ID] = &im
		}
	}
	return l, nil
}

var formatExt = map[string]string{"jpeg": "jpg", "png": "png", "webp": "webp", "gif": "gif"}

// sniffAudio recognises common audio files by their first bytes and returns their extension ("" if not audio).
func sniffAudio(data []byte) string {
	has := func(off int, s string) bool { return len(data) >= off+len(s) && string(data[off:off+len(s)]) == s }
	switch {
	case has(0, "fLaC"):
		return "flac"
	case has(0, "RIFF") && has(8, "WAVE"):
		return "wav"
	case has(0, "OggS"):
		if bytes.Contains(data[:min(len(data), 128)], []byte("OpusHead")) {
			return "opus"
		}
		return "ogg"
	case has(0, "ID3"):
		return "mp3"
	case has(4, "ftyp") && (has(8, "M4A ") || has(8, "M4B ") || has(8, "mp42") || has(8, "isom") || has(8, "dash")):
		return "m4a"
	case len(data) > 2 && data[0] == 0xFF && data[1]&0xF6 == 0xF0: // ADTS AAC
		return "aac"
	case len(data) > 2 && data[0] == 0xFF && data[1]&0xE0 == 0xE0: // MPEG audio frame
		return "mp3"
	}
	return ""
}

// Add stores an image or audio file. Adding the same content again returns the existing entry (moved to set if given).
func (l *Library) Add(name, set string, data []byte, source string) (*Image, error) {
	kind, ext := "image", ""
	format, w, h, err := decodeConfig(data)
	if err == nil {
		ext = formatExt[format]
	} else if ext = sniffAudio(data); ext != "" {
		kind = "audio"
	} else {
		return nil, fmt.Errorf("%s: not a JPEG, PNG, WebP or GIF image, nor an MP3, FLAC, WAV, OGG/Opus or M4A/AAC audio file", name)
	}
	sum := sha256.Sum256(data)
	id := hex.EncodeToString(sum[:8])
	set = cleanSet(set)
	l.mu.Lock()
	defer l.mu.Unlock()
	if im, ok := l.items[id]; ok {
		if set != "" && im.Set != set {
			im.Set = set
			if err := l.saveMeta(im); err != nil {
				return nil, err
			}
		}
		return im, nil
	}
	im := &Image{
		ID: id, Kind: kind, Name: filepath.Base(name), Set: set, Ext: ext, Size: int64(len(data)),
		Width: w, Height: h, Added: time.Now().UTC(), Source: source,
	}
	if err := writeFileAtomic(l.Path(im), data); err != nil {
		return nil, err
	}
	if kind == "image" {
		if thumb, err := makeThumb(data, 384); err == nil {
			_ = writeFileAtomic(l.ThumbPath(id), thumb)
		}
	}
	if err := l.saveMeta(im); err != nil {
		return nil, err
	}
	l.items[id] = im
	return im, nil
}

func (l *Library) saveMeta(im *Image) error {
	b, _ := json.MarshalIndent(im, "", "  ")
	return writeFileAtomic(filepath.Join(l.dir, im.ID+".json"), b)
}

// Path of the original file.
func (l *Library) Path(im *Image) string { return filepath.Join(l.dir, im.ID+"."+im.Ext) }

// ThumbPath of the thumbnail.
func (l *Library) ThumbPath(id string) string { return filepath.Join(l.dir, id+".thumb.jpg") }

// Get returns one image.
func (l *Library) Get(id string) (*Image, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	im, ok := l.items[id]
	if !ok {
		return nil, ErrNotFound
	}
	c := *im
	return &c, nil
}

// List returns all images, newest first.
func (l *Library) List() []Image {
	l.mu.RLock()
	out := make([]Image, 0, len(l.items))
	for _, im := range l.items {
		out = append(out, *im)
	}
	l.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Added.Equal(out[j].Added) {
			return out[i].ID < out[j].ID
		}
		return out[i].Added.After(out[j].Added)
	})
	return out
}

// Update changes name and/or set.
func (l *Library) Update(id string, name, set *string) (*Image, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	im, ok := l.items[id]
	if !ok {
		return nil, ErrNotFound
	}
	if name != nil && strings.TrimSpace(*name) != "" {
		im.Name = strings.TrimSpace(*name)
	}
	if set != nil {
		im.Set = cleanSet(*set)
	}
	if err := l.saveMeta(im); err != nil {
		return nil, err
	}
	c := *im
	return &c, nil
}

// Delete removes an image and its files.
func (l *Library) Delete(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	im, ok := l.items[id]
	if !ok {
		return ErrNotFound
	}
	delete(l.items, id)
	_ = os.Remove(l.Path(im))
	_ = os.Remove(l.ThumbPath(id))
	return os.Remove(filepath.Join(l.dir, id+".json"))
}

func cleanSet(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 60 {
		s = s[:60]
	}
	return s
}

func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}
