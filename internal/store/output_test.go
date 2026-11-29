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

func TestLibraryAcceptsAudio(t *testing.T) {
	lib, err := openLibrary(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wav := append([]byte("RIFF\x24\x00\x00\x00WAVEfmt "), make([]byte, 32)...)
	im, err := lib.Add("clip.wav", "drops", wav, "")
	if err != nil {
		t.Fatal(err)
	}
	if im.Kind != "audio" || im.Ext != "wav" || im.Set != "drops" {
		t.Fatalf("got %+v", im)
	}
	for name, data := range map[string][]byte{
		"a.flac": []byte("fLaC\x00\x00\x00\x22"), "b.mp3": []byte("ID3\x04\x00\x00"), "c.opus": []byte("OggS\x00\x02........OpusHead"),
	} {
		got, err := lib.Add(name, "", data, "")
		if err != nil || got.Kind != "audio" {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
	}
	if _, err := lib.Add("notes.txt", "", []byte("hello"), ""); err == nil {
		t.Fatal("text file should be rejected")
	}
}
