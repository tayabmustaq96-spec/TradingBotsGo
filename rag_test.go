package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestChunkText(t *testing.T) {
	text := strings.Repeat("word ", 1000) // 5000 chars
	chunks := chunkText(text, 800, 100)
	if len(chunks) < 6 || len(chunks) > 9 {
		t.Fatalf("got %d chunks", len(chunks))
	}
	for i, c := range chunks {
		if len(c) > 800 {
			t.Fatalf("chunk %d is %d chars", i, len(c))
		}
	}
	if got := chunkText("short", 800, 100); len(got) != 1 || got[0] != "short" {
		t.Fatalf("short text: %q", got)
	}
	if got := chunkText("   ", 800, 100); len(got) != 0 {
		t.Fatalf("blank text: %q", got)
	}
}

// fakeEmbed maps text to a vector of keyword counts, so retrieval is deterministic offline.
func fakeEmbed(texts []string, _ string) ([][]float32, error) {
	keys := []string{"rbi", "inflation", "earnings", "crude"}
	out := make([][]float32, len(texts))
	for i, s := range texts {
		v := make([]float32, len(keys))
		for j, k := range keys {
			v[j] = float32(strings.Count(strings.ToLower(s), k))
		}
		out[i] = v
	}
	return out, nil
}

func TestIngestRetrieve(t *testing.T) {
	t.Chdir(t.TempDir())
	embedFn, ragIndex = fakeEmbed, nil
	t.Cleanup(func() { embedFn, ragIndex = voyageEmbed, nil })

	docs := []rawDoc{
		{source: "a", title: "RBI", text: "RBI holds repo rate; inflation outlook steady. RBI governor speaks."},
		{source: "b", title: "Oil", text: "Crude jumps on supply cuts; crude above 90."},
		{source: "c", title: "Q3", text: "Bank earnings beat estimates; earnings season strong."},
	}
	if n, err := ragIngest(docs); err != nil || n != 3 {
		t.Fatalf("ingest: n=%d err=%v", n, err)
	}
	if n, _ := ragIngest(docs); n != 0 {
		t.Fatalf("re-ingest embedded %d duplicate chunks", n)
	}

	ragIndex = nil // prove it round-trips through the file
	if err := loadIndex(); err != nil || len(ragIndex) != 3 {
		t.Fatalf("loadIndex: %d chunks, err=%v", len(ragIndex), err)
	}
	hits, err := ragRetrieve("what did the RBI say?")
	if err != nil || hits[0].Source != "a" {
		t.Fatalf("top hit %+v err=%v", hits, err)
	}
	if hits, _ := ragRetrieve("crude oil"); hits[0].Source != "b" {
		t.Fatalf("crude top hit %s", hits[0].Source)
	}
}

// A `rag ingest` from another process (cron, shell) must reach the running bot without a restart.
func TestIndexReloadsWhenFileChanges(t *testing.T) {
	t.Chdir(t.TempDir())
	embedFn, ragIndex, ragLoadedMod = fakeEmbed, nil, time.Time{}
	t.Cleanup(func() { embedFn, ragIndex, ragLoadedMod = voyageEmbed, nil, time.Time{} })

	if _, err := ragIngest([]rawDoc{{source: "old", text: "earnings season"}}); err != nil {
		t.Fatal(err)
	}
	if err := loadIndex(); err != nil {
		t.Fatal(err)
	}
	// simulate the other process: same file, new content, newer mtime
	os.WriteFile(ragIndexPath, []byte(`[{"id":"x","source":"new","text":"crude","vec":[0,0,0,1]}]`), 0o644)
	future := time.Now().Add(time.Minute)
	os.Chtimes(ragIndexPath, future, future)

	hits, err := ragRetrieve("crude")
	if err != nil || len(hits) != 1 || hits[0].Source != "new" {
		t.Fatalf("not reloaded: %+v err=%v", hits, err)
	}

	os.WriteFile(ragIndexPath, []byte("{broken"), 0o644)
	later := future.Add(time.Minute)
	os.Chtimes(ragIndexPath, later, later)
	if hits, err := ragRetrieve("crude"); err != nil || hits[0].Source != "new" {
		t.Fatalf("broken file should keep old index: %+v err=%v", hits, err)
	}
}
