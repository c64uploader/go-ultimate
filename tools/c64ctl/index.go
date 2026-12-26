// Binary search index library for c64ctl.
//
// Performance Optimizations:
// 1. Binary Cache Layout (C64F v1):
//    Stores packed 1-byte extension IDs (ExtToID) and folder IDs (FolderToID) in contiguous tables
//    to allow O(1) candidate rejection during type (-t) or folder (-f) filtering without path parsing.
// 2. Zero-Allocation String Pool:
//    File paths are stored relative to the collection root in a contiguous byte pool with 32-bit uint
//    offsets. Candidate evaluation reads slice views directly from data without heap string allocations.
// 3. In-Place ASCII Case-Insensitive Matching:
//    ContainsIgnoreCaseBytes performs sub-slice matching directly over raw byte arrays in ASCII,
//    eliminating string lowercasing (strings.ToLower) and heap memory churn.
// 4. Literal Prefix Pre-Filtering:
//    For regex queries, re.LiteralPrefix extracts any required plain prefix substring (if available).
//    Candidate paths must pass ContainsIgnoreCaseBytes for the literal prefix before invoking
//    the regex NFA matcher, eliminating unnecessary re.Match calls.
// 5. Parallel Goroutine Worker Scanning:
//    Index.Find partitions the binary index into chunks across runtime.NumCPU() worker goroutines to
//    execute searches concurrently in parallel.
// 6. Fast Single-Pass Binary Encoder (BuildIndexBytes):
//    Uses fast prefix stripping (strings.TrimPrefix) instead of filepath.Rel (avoiding millions of path
//    allocations) and pre-allocates the exact destination byte array with direct binary.LittleEndian writes.
//
// The binary index file (cache.bin) is created by cmdBuildCache and stored in os.UserCacheDir()/c64ctl/cache.bin.

package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"unicode"
)

const (
	// IndexMagic is the 4-byte header identifying a c64ctl binary cache.
	IndexMagic = "C64F"
	// IndexVersion is the current binary format version.
	IndexVersion = uint32(1)
)

// SearchDirs lists top-level collection folders scanned by default.
var SearchDirs = []string{"Games", "Demos", "Music", "Discmags", "Tools", "Graphics"}

// CacheExtensions lists file extensions included in the search index.
var CacheExtensions = []string{"prg", "d64", "d71", "d81", "g64", "crt", "tap", "t64", "sid", "mod"}

var cacheExtSet = func() map[string]bool {
	s := make(map[string]bool, len(CacheExtensions))
	for _, e := range CacheExtensions {
		s[e] = true
	}
	return s
}()

// ExtToID maps file extension strings to binary table IDs.
var ExtToID = map[string]uint8{
	"prg": 1,
	"crt": 2,
	"d64": 3,
	"d71": 4,
	"d81": 5,
	"g64": 6,
	"tap": 7,
	"t64": 8,
	"sid": 9,
	"mod": 10,
}

// FolderToID maps top-level collection folder names to binary table IDs.
var FolderToID = map[string]uint8{
	"games":    1,
	"demos":    2,
	"music":    3,
	"discmags": 4,
	"tools":    5,
	"graphics": 6,
}

// WalkCollection scans the collection root directory for supported files using WalkFiles.
func WalkCollection(root string) ([]string, error) {
	roots := make([]string, 0, len(SearchDirs))
	matchedDirs := make([]string, 0, len(SearchDirs))
	for _, dir := range SearchDirs {
		fullPath := filepath.Join(root, dir)
		if info, err := os.Stat(fullPath); err == nil && info.IsDir() {
			roots = append(roots, fullPath)
			matchedDirs = append(matchedDirs, dir)
		}
	}
	if len(roots) == 0 {
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			roots = append(roots, root)
			matchedDirs = append(matchedDirs, filepath.Base(root))
		}
	}

	workers := runtime.NumCPU()
	if workers < 1 {
		workers = 4
	}

	if len(matchedDirs) > 0 {
		fmt.Printf("Scanning %s (%s) using %d worker threads...\n", root, strings.Join(matchedDirs, ", "), workers)
	} else {
		fmt.Printf("Scanning %s using %d worker threads...\n", root, workers)
	}

	return WalkFiles(WalkOptions{
		Roots:      roots,
		Extensions: cacheExtSet,
		Workers:    workers,
	})
}

// BuildIndexFile scans root directory and writes the binary index file to targetPath.
func BuildIndexFile(root string, targetPath string) error {
	allFiles, err := WalkCollection(root)
	if err != nil {
		return err
	}

	binData, err := BuildIndexBytes(allFiles, root)
	if err != nil {
		return fmt.Errorf("encoding binary cache: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(targetPath, binData, 0644); err != nil {
		return err
	}

	fmt.Printf("\nCached %d files to %s (%d KB)\n", len(allFiles), targetPath, len(binData)/1024)
	return nil
}

// FindOptions configures search filters and limit for Index.Find.
type FindOptions struct {
	Query        string
	FilterType   string
	FilterFolder string
	Limit        int
	Fuzzy        bool
}

// FindResult contains search results and match counts.
type FindResult struct {
	Matches      []string
	TotalMatches int
	Displayed    int
}

// Index represents a zero-allocation binary search index for a file collection.
type Index struct {
	root           string
	data           []byte
	entryCount     int
	extTable       []byte
	folderTable    []byte
	offsetTablePos int
	stringPoolPos  int
	stringPool     []byte
}

// OpenIndex loads an Index from binary cache bytes.
func OpenIndex(data []byte, root string) (*Index, error) {
	if len(data) < 16 {
		return nil, fmt.Errorf("index data too short")
	}
	if string(data[0:4]) != IndexMagic {
		return nil, fmt.Errorf("invalid index magic: %q", string(data[0:4]))
	}
	ver := binary.LittleEndian.Uint32(data[4:8])
	if ver != IndexVersion {
		return nil, fmt.Errorf("unsupported index version %d (expected %d)", ver, IndexVersion)
	}

	entryCount := int(binary.LittleEndian.Uint32(data[8:12]))
	if entryCount < 0 {
		return nil, fmt.Errorf("invalid index entry count %d", entryCount)
	}

	offsetTablePos := 16 + 2*entryCount
	stringPoolPos := offsetTablePos + (entryCount+1)*4

	if len(data) < stringPoolPos {
		return nil, fmt.Errorf("corrupted index data")
	}

	extTable := data[16 : 16+entryCount]
	folderTable := data[16+entryCount : 16+2*entryCount]

	return &Index{
		root:           root,
		data:           data,
		entryCount:     entryCount,
		extTable:       extTable,
		folderTable:    folderTable,
		offsetTablePos: offsetTablePos,
		stringPoolPos:  stringPoolPos,
		stringPool:     data[stringPoolPos:],
	}, nil
}

// LoadIndex reads a binary index file from disk and initializes an Index.
func LoadIndex(path string, root string) (*Index, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return OpenIndex(data, root)
}

// BuildIndexBytes encodes file paths into a binary index byte stream.
func BuildIndexBytes(allFiles []string, root string) ([]byte, error) {
	entryCount := len(allFiles)
	rootPrefix := root
	if !strings.HasSuffix(rootPrefix, string(filepath.Separator)) {
		rootPrefix += string(filepath.Separator)
	}

	// Pass 1: Calculate total string pool size
	totalPoolLen := 0
	for _, file := range allFiles {
		rel := strings.TrimPrefix(file, rootPrefix)
		totalPoolLen += len(rel)
	}

	// Pass 2: Allocate exact contiguous byte array
	headerLen := 16
	extTablePos := headerLen
	folderTablePos := extTablePos + entryCount
	offsetTablePos := folderTablePos + entryCount
	stringPoolPos := offsetTablePos + (entryCount+1)*4
	totalSize := stringPoolPos + totalPoolLen

	buf := make([]byte, totalSize)

	// Write Header
	copy(buf[0:4], IndexMagic)
	binary.LittleEndian.PutUint32(buf[4:8], IndexVersion)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(entryCount))
	binary.LittleEndian.PutUint32(buf[12:16], 0) // reserved

	poolOffset := uint32(0)
	for i, file := range allFiles {
		rel := strings.TrimPrefix(file, rootPrefix)

		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(file)), ".")
		buf[extTablePos+i] = ExtToID[ext]

		topFolder := strings.SplitN(rel, string(filepath.Separator), 2)[0]
		buf[folderTablePos+i] = FolderToID[strings.ToLower(topFolder)]

		binary.LittleEndian.PutUint32(buf[offsetTablePos+i*4:], poolOffset)
		copy(buf[stringPoolPos+int(poolOffset):], rel)
		poolOffset += uint32(len(rel))
	}
	binary.LittleEndian.PutUint32(buf[offsetTablePos+entryCount*4:], poolOffset)

	return buf, nil
}

// Find searches the index using the provided options.
func (idx *Index) Find(opts FindOptions) (FindResult, error) {
	var targetExtID uint8
	if opts.FilterType != "" {
		extKey := strings.TrimPrefix(strings.ToLower(opts.FilterType), ".")
		id, ok := ExtToID[extKey]
		if !ok {
			return FindResult{}, nil
		}
		targetExtID = id
	}

	var targetFolderID uint8
	if opts.FilterFolder != "" {
		folderKey := strings.ToLower(opts.FilterFolder)
		id, ok := FolderToID[folderKey]
		if !ok {
			return FindResult{}, nil
		}
		targetFolderID = id
	}

	var re *regexp.Regexp
	var literalPrefix string
	if !opts.Fuzzy && opts.Query != "" && strings.ContainsAny(opts.Query, ".*+?^$()[]{}|\\") {
		var err error
		re, err = regexp.Compile("(?i)" + opts.Query)
		if err != nil {
			return FindResult{}, fmt.Errorf("invalid regex query %q: %w", opts.Query, err)
		}
		literalPrefix, _ = re.LiteralPrefix()
	}

	numWorkers := runtime.NumCPU()
	if numWorkers < 1 {
		numWorkers = 1
	}
	if idx.entryCount < 5000 {
		numWorkers = 1
	}

	type matchItem struct {
		index int
		score int
	}

	chunkSize := (idx.entryCount + numWorkers - 1) / numWorkers
	matchedIndices := make([][]matchItem, numWorkers)

	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			startIdx := workerID * chunkSize
			endIdx := startIdx + chunkSize
			if endIdx > idx.entryCount {
				endIdx = idx.entryCount
			}

			var local []matchItem
			for i := startIdx; i < endIdx; i++ {
				if targetExtID != 0 && idx.extTable[i] != targetExtID {
					continue
				}

				if targetFolderID != 0 && idx.folderTable[i] != targetFolderID {
					continue
				}

				relStart := binary.LittleEndian.Uint32(idx.data[idx.offsetTablePos+i*4 : idx.offsetTablePos+(i+1)*4])
				relEnd := binary.LittleEndian.Uint32(idx.data[idx.offsetTablePos+(i+1)*4 : idx.offsetTablePos+(i+2)*4])
				relBytes := idx.stringPool[relStart:relEnd]

				score := 0
				if opts.Query != "" {
					if opts.Fuzzy {
						ok, s := FuzzyMatchBytes(relBytes, opts.Query)
						if !ok {
							continue
						}
						score = s
					} else if re != nil {
						if literalPrefix != "" && !ContainsIgnoreCaseBytes(relBytes, literalPrefix) {
							continue
						}
						if !re.Match(relBytes) {
							continue
						}
					} else if !ContainsIgnoreCaseBytes(relBytes, opts.Query) {
						continue
					}
				}

				local = append(local, matchItem{index: i, score: score})
			}
			matchedIndices[workerID] = local
		}(w)
	}
	wg.Wait()

	var allItems []matchItem
	for _, local := range matchedIndices {
		allItems = append(allItems, local...)
	}

	if opts.Fuzzy && len(allItems) > 1 {
		sort.SliceStable(allItems, func(i, j int) bool {
			return allItems[i].score > allItems[j].score
		})
	}

	var matches []string
	for _, item := range allItems {
		i := item.index
		relStart := binary.LittleEndian.Uint32(idx.data[idx.offsetTablePos+i*4 : idx.offsetTablePos+(i+1)*4])
		relEnd := binary.LittleEndian.Uint32(idx.data[idx.offsetTablePos+(i+1)*4 : idx.offsetTablePos+(i+2)*4])
		relPath := string(idx.stringPool[relStart:relEnd])
		matches = append(matches, filepath.Join(idx.root, relPath))
	}

	total := len(matches)
	displayed := total
	if opts.Limit > 0 && total > opts.Limit {
		displayed = opts.Limit
		matches = matches[:opts.Limit]
	}

	return FindResult{
		Matches:      matches,
		TotalMatches: total,
		Displayed:    displayed,
	}, nil
}

// FuzzyMatchBytes checks if query fuzzy matches s case-insensitively.
// Returns true and a match score (higher is better) if matched.
func FuzzyMatchBytes(s []byte, query string) (bool, int) {
	terms := strings.Fields(query)
	if len(terms) == 0 {
		return true, 0
	}

	totalScore := 0
	for _, term := range terms {
		ok, score := fuzzyMatchSingleTerm(s, term)
		if !ok {
			return false, 0
		}
		totalScore += score
	}
	return true, totalScore
}

func fuzzyMatchSingleTerm(s []byte, query string) (bool, int) {
	if query == "" {
		return true, 0
	}

	if !isASCII(query) {
		return fuzzyMatchRunes([]rune(string(s)), []rune(query))
	}

	qLen := len(query)
	if qLen > len(s) {
		return false, 0
	}

	var positionBuffer [64]int
	positions := positionBuffer[:]
	if qLen > len(positionBuffer) {
		positions = make([]int, qLen)
	} else {
		positions = positions[:qLen]
	}

	bestScore := 0
	matched := false
	for endIdx := qLen - 1; endIdx < len(s); endIdx++ {
		if !byteEqualIgnoreCase(s[endIdx], query[qLen-1]) {
			continue
		}

		positions[qLen-1] = endIdx
		qIdx := qLen - 2
		for sIdx := endIdx - 1; qIdx >= 0 && sIdx >= 0; sIdx-- {
			if byteEqualIgnoreCase(s[sIdx], query[qIdx]) {
				positions[qIdx] = sIdx
				qIdx--
			}
		}
		if qIdx >= 0 {
			continue
		}

		score := scoreByteMatch(s, positions)
		if score > 0 && (!matched || score > bestScore) {
			bestScore = score
			matched = true
		}
	}

	return matched, bestScore
}

func fuzzyMatchRunes(s, query []rune) (bool, int) {
	if len(query) > len(s) {
		return false, 0
	}

	bestScore := 0
	matched := false
	var positionBuffer [64]int
	positions := positionBuffer[:]
	if len(query) > len(positionBuffer) {
		positions = make([]int, len(query))
	} else {
		positions = positions[:len(query)]
	}

	for endIdx := len(query) - 1; endIdx < len(s); endIdx++ {
		if unicode.ToLower(s[endIdx]) != unicode.ToLower(query[len(query)-1]) {
			continue
		}

		positions[len(query)-1] = endIdx
		qIdx := len(query) - 2
		for sIdx := endIdx - 1; qIdx >= 0 && sIdx >= 0; sIdx-- {
			if unicode.ToLower(s[sIdx]) == unicode.ToLower(query[qIdx]) {
				positions[qIdx] = sIdx
				qIdx--
			}
		}
		if qIdx >= 0 {
			continue
		}

		score := scoreRuneMatch(s, positions)
		if score > 0 && (!matched || score > bestScore) {
			bestScore = score
			matched = true
		}
	}

	return matched, bestScore
}

func scoreByteMatch(s []byte, positions []int) int {
	score := 10 + fuzzyBoundaryScore(s, positions[0])
	consecutive := 0
	contiguous := true
	for i := 1; i < len(positions); i++ {
		gap := positions[i] - positions[i-1] - 1
		if gap == 0 {
			consecutive++
		} else {
			consecutive = 0
			contiguous = false
		}
		score += 10 + fuzzyBoundaryScore(s, positions[i]) + consecutiveScore(consecutive) - gap*3
	}
	if contiguous {
		score += 1000
	}
	if positions[0] > bytesLastIndexSlash(s) {
		score += 500
	}
	return fuzzyPassingScore(score, len(positions))
}

func scoreRuneMatch(s []rune, positions []int) int {
	score := 10 + fuzzyBoundaryScoreRunes(s, positions[0])
	consecutive := 0
	contiguous := true
	for i := 1; i < len(positions); i++ {
		gap := positions[i] - positions[i-1] - 1
		if gap == 0 {
			consecutive++
		} else {
			consecutive = 0
			contiguous = false
		}
		score += 10 + fuzzyBoundaryScoreRunes(s, positions[i]) + consecutiveScore(consecutive) - gap*3
	}
	if contiguous {
		score += 1000
	}
	if positions[0] > lastRuneSlash(s) {
		score += 500
	}
	return fuzzyPassingScore(score, len(positions))
}

func fuzzyPassingScore(score, queryLength int) int {
	minScore := queryLength * 15
	if minScore < 25 {
		minScore = 25
	}
	if score < minScore {
		return 0
	}
	return score
}

func consecutiveScore(consecutive int) int {
	if consecutive == 0 {
		return 0
	}
	return 30 + consecutive*10
}

func fuzzyBoundaryScore(s []byte, i int) int {
	if isBoundary(s, i) {
		return 40
	}
	return 0
}

func fuzzyBoundaryScoreRunes(s []rune, i int) int {
	if isBoundaryRune(s, i) {
		return 40
	}
	return 0
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func byteEqualIgnoreCase(b1, b2 byte) bool {
	if b1 == b2 {
		return true
	}
	if b1 >= 'A' && b1 <= 'Z' {
		b1 += 'a' - 'A'
	}
	if b2 >= 'A' && b2 <= 'Z' {
		b2 += 'a' - 'A'
	}
	return b1 == b2
}

func isBoundary(s []byte, i int) bool {
	if i == 0 {
		return true
	}
	prev := s[i-1]
	if prev == '/' || prev == '\\' || prev == '-' || prev == '_' || prev == '.' || prev == ' ' || prev == '(' || prev == ']' {
		return true
	}
	curr := s[i]
	if curr >= 'A' && curr <= 'Z' && prev >= 'a' && prev <= 'z' {
		return true
	}
	return false
}

func isBoundaryRune(s []rune, i int) bool {
	if i == 0 {
		return true
	}
	prev := s[i-1]
	if prev == '/' || prev == '\\' || prev == '-' || prev == '_' || prev == '.' || prev == ' ' || prev == '(' || prev == ']' {
		return true
	}
	return unicode.IsUpper(s[i]) && unicode.IsLower(prev)
}

func bytesLastIndexSlash(s []byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' || s[i] == '\\' {
			return i
		}
	}
	return -1
}

func lastRuneSlash(s []rune) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' || s[i] == '\\' {
			return i
		}
	}
	return -1
}

// ContainsIgnoreCaseBytes checks if s contains substr case-insensitively without string allocations.
func ContainsIgnoreCaseBytes(s []byte, substr string) bool {
	if len(substr) == 0 {
		return true
	}
	if len(substr) > len(s) {
		return false
	}

	b0 := substr[0]
	var l0, u0 byte
	if b0 >= 'A' && b0 <= 'Z' {
		u0 = b0
		l0 = b0 + ('a' - 'A')
	} else if b0 >= 'a' && b0 <= 'z' {
		l0 = b0
		u0 = b0 - ('a' - 'A')
	} else {
		l0 = b0
		u0 = b0
	}

	maxIdx := len(s) - len(substr)
	for i := 0; i <= maxIdx; i++ {
		c := s[i]
		if c != l0 && c != u0 {
			continue
		}
		match := true
		for j := 1; j < len(substr); j++ {
			sc := s[i+j]
			subc := substr[j]
			if sc == subc {
				continue
			}
			if sc >= 'A' && sc <= 'Z' {
				sc += 'a' - 'A'
			}
			if subc >= 'A' && subc <= 'Z' {
				subc += 'a' - 'A'
			}
			if sc != subc {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
