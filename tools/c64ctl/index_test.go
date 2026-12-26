package main

import (
	"path/filepath"
	"testing"
)

func TestIndex_BuildAndFind(t *testing.T) {
	root := "/test/root"
	files := []string{
		filepath.Join(root, "Games/Action/Stix.crt"),
		filepath.Join(root, "Games/Action/Karate.d64"),
		filepath.Join(root, "Music/Pop/Song.sid"),
		filepath.Join(root, "Demos/Scene/Demo.prg"),
	}

	data, err := BuildIndexBytes(files, root)
	if err != nil {
		t.Fatalf("BuildIndexBytes failed: %v", err)
	}

	idx, err := OpenIndex(data, root)
	if err != nil {
		t.Fatalf("OpenIndex failed: %v", err)
	}

	// Test 1: Plain query
	res, err := idx.Find(FindOptions{Query: "stix"})
	if err != nil {
		t.Fatalf("Find failed: %v", err)
	}
	if len(res.Matches) != 1 || res.Matches[0] != files[0] {
		t.Errorf("expected 1 match for 'stix', got %v", res.Matches)
	}

	// Test 2: Filter by type
	res, err = idx.Find(FindOptions{FilterType: "d64"})
	if err != nil {
		t.Fatalf("Find failed: %v", err)
	}
	if len(res.Matches) != 1 || res.Matches[0] != files[1] {
		t.Errorf("expected 1 match for d64, got %v", res.Matches)
	}

	// Test 3: Filter by folder
	res, err = idx.Find(FindOptions{FilterFolder: "Music"})
	if err != nil {
		t.Fatalf("Find failed: %v", err)
	}
	if len(res.Matches) != 1 || res.Matches[0] != files[2] {
		t.Errorf("expected 1 match for Music folder, got %v", res.Matches)
	}

	// Test 4: Regex query
	res, err = idx.Find(FindOptions{Query: "stix|karate"})
	if err != nil {
		t.Fatalf("Find failed: %v", err)
	}
	if len(res.Matches) != 2 {
		t.Errorf("expected 2 matches for regex OR, got %d", len(res.Matches))
	}

	// Test 5: Optional quantifier regex (e.g. stix?)
	res, err = idx.Find(FindOptions{Query: "stix?"})
	if err != nil {
		t.Fatalf("Find failed: %v", err)
	}
	if len(res.Matches) != 1 || res.Matches[0] != files[0] {
		t.Errorf("expected 1 match for 'stix?', got %v", res.Matches)
	}

	// Test 6: Invalid filter type should return 0 matches, not all
	res, err = idx.Find(FindOptions{FilterType: "nonexistent"})
	if err != nil {
		t.Fatalf("Find failed: %v", err)
	}
	if len(res.Matches) != 0 {
		t.Errorf("expected 0 matches for invalid filter type, got %d", len(res.Matches))
	}

	// Test 7: Invalid filter folder should return 0 matches, not all
	res, err = idx.Find(FindOptions{FilterFolder: "NonExistentFolder"})
	if err != nil {
		t.Fatalf("Find failed: %v", err)
	}
	if len(res.Matches) != 0 {
		t.Errorf("expected 0 matches for invalid filter folder, got %d", len(res.Matches))
	}

	// Test 8: Fuzzy search
	res, err = idx.Find(FindOptions{Query: "gkar", Fuzzy: true})
	if err != nil {
		t.Fatalf("Find failed: %v", err)
	}
	if len(res.Matches) != 1 || res.Matches[0] != files[1] {
		t.Errorf("expected 1 fuzzy match for 'gkar' (Karate.d64), got %v", res.Matches)
	}
}

func TestFuzzyMatchBytes(t *testing.T) {
	tests := []struct {
		target   string
		query    string
		expected bool
	}{
		{"Games/Action/International Karate.d64", "ikarate", true},
		{"Games/Action/International Karate.d64", "gakarate", true},
		{"Games/Action/International Karate.d64", "stix", false},
		{"Music/Pop/Song.sid", "msid", true},
		{"Music/Pop/Song.sid", "xyz", false},
	}

	for _, tt := range tests {
		matched, _ := FuzzyMatchBytes([]byte(tt.target), tt.query)
		if matched != tt.expected {
			t.Errorf("FuzzyMatchBytes(%q, %q) = %v, want %v", tt.target, tt.query, matched, tt.expected)
		}
	}
}

func TestFuzzyMatchBytesEdgeCases(t *testing.T) {
	tests := []struct {
		name   string
		target string
		query  string
		want   bool
	}{
		{"empty query", "Games/Karate.d64", "", true},
		{"whitespace query", "Games/Karate.d64", " \t ", true},
		{"one character", "Games/Karate.d64", "g", true},
		{"regex metacharacters literal", "Games/C++/foo[1].prg", "c++ foo[", true},
		{"unicode case insensitive", "Games/Kärate.d64", "KÄRATE", true},
		{"windows separators", `Games\Action\Karate.d64`, "karate", true},
		{"missing multi term", "Games/Action/Karate.d64", "games csdb karate", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := FuzzyMatchBytes([]byte(tt.target), tt.query)
			if got != tt.want {
				t.Errorf("FuzzyMatchBytes(%q, %q) = %v, want %v", tt.target, tt.query, got, tt.want)
			}
		})
	}
}

func TestFuzzyMatchBytesUsesBestAlignment(t *testing.T) {
	target := []byte("Games/a---b-------------------later/ABC.prg")
	matched, score := FuzzyMatchBytes(target, "abc")
	if !matched {
		t.Fatal("expected fuzzy match")
	}
	if score < 1500 {
		t.Errorf("score = %d, want contiguous basename bonus from later ABC alignment", score)
	}
}

func TestFuzzyMatchBytesLongQuery(t *testing.T) {
	query := "abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyz"
	target := []byte("Games/" + query + ".prg")
	matched, score := FuzzyMatchBytes(target, query)
	if !matched || score == 0 {
		t.Fatalf("FuzzyMatchBytes long query matched=%v score=%d", matched, score)
	}
}

func TestIndexFindFuzzyRanking(t *testing.T) {
	root := "/test/root"
	files := []string{
		filepath.Join(root, "Games/Action/Karate Trainer/K-a-r-a-t-e.d64"),
		filepath.Join(root, "Games/Action/Killer Arcade Racing And Tournament Edition.d64"),
		filepath.Join(root, "Music/Karate/Karate.sid"),
		filepath.Join(root, "Games/Action/Karate.d64"),
	}

	data, err := BuildIndexBytes(files, root)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := OpenIndex(data, root)
	if err != nil {
		t.Fatal(err)
	}

	res, err := idx.Find(FindOptions{Query: "karate", Fuzzy: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Matches) != 4 {
		t.Fatalf("got %d matches, want 4: %v", len(res.Matches), res.Matches)
	}
	if res.Matches[0] != files[2] || res.Matches[1] != files[3] {
		t.Errorf("exact basename matches not ranked first in stable order: %v", res.Matches)
	}

	res, err = idx.Find(FindOptions{
		Query:        "games karate",
		FilterType:   "d64",
		FilterFolder: "Games",
		Limit:        2,
		Fuzzy:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalMatches != 3 {
		t.Errorf("TotalMatches = %d, want 3", res.TotalMatches)
	}
	if res.Displayed != 2 || len(res.Matches) != 2 {
		t.Errorf("Displayed=%d len(Matches)=%d, want 2", res.Displayed, len(res.Matches))
	}
	if res.Matches[0] != files[3] {
		t.Errorf("best filtered match = %q, want %q", res.Matches[0], files[3])
	}
}

func TestIndexFindFuzzyStableTies(t *testing.T) {
	root := "/test/root"
	files := []string{
		filepath.Join(root, "Games/One/Karate.d64"),
		filepath.Join(root, "Games/Two/Karate.d64"),
	}
	data, err := BuildIndexBytes(files, root)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := OpenIndex(data, root)
	if err != nil {
		t.Fatal(err)
	}

	res, err := idx.Find(FindOptions{Query: "karate", Fuzzy: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Matches) != 2 || res.Matches[0] != files[0] || res.Matches[1] != files[1] {
		t.Errorf("stable tie ordering = %v, want %v", res.Matches, files)
	}
}

func TestOpenIndex_CorruptedData(t *testing.T) {
	// Test header too short
	_, err := OpenIndex([]byte("C64F"), "/root")
	if err == nil {
		t.Errorf("expected error for short header, got nil")
	}

	// Test corrupted entry count without panic
	corrupted := make([]byte, 20)
	copy(corrupted[0:4], IndexMagic)
	// uint32 version = 1
	corrupted[4] = 1
	// uint32 entryCount = 10000 (larger than byte slice)
	corrupted[8] = 0x10
	corrupted[9] = 0x27

	_, err = OpenIndex(corrupted, "/root")
	if err == nil {
		t.Errorf("expected error for corrupted slice bounds, got nil")
	}
}
