package store

import "testing"

func TestWriteOutputKinds(t *testing.T) {
	runs, err := openRuns(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := runs.Create(&Run{ID: "20261129-120000-abcdef"}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"song.FLAC": "audio", "a.mp3": "audio", "b.opus": "audio", "c.wav": "audio",
		"clip.mp4": "video", "x.bin": "other",
	} {
		o, err := runs.WriteOutput("20261129-120000-abcdef", 1, "9", name, []byte("data"))
		if err != nil {
			t.Fatal(err)
		}
		if o.Kind != want || o.Bytes != 4 {
			t.Errorf("%s: kind %q bytes %d, want %q 4", name, o.Kind, o.Bytes, want)
		}
	}
}
