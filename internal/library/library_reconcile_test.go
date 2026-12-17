package library

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mstrhakr/audplexus/internal/database"
)

func TestCandidateLibraryPathsIncludesNewAndLegacyLayouts(t *testing.T) {
	root := filepath.Join("testdata", "library")
	book := &database.Book{
		Title:          "Harry Potter and the Order of the Phoenix",
		Author:         "J.K. Rowling",
		Series:         "Harry Potter",
		SeriesPosition: "5",
	}

	paths := candidateLibraryPaths(book, root)

	wantNew := filepath.Join(root, "J.K. Rowling", "Harry Potter and the Order of the Phoenix", "Harry Potter and the Order of the Phoenix - J.K. Rowling.m4b")
	wantLegacySeries := filepath.Join(root, "J.K. Rowling", "Harry Potter and the Order of the Phoenix - Harry Potter, Book 5", "Harry Potter and the Order of the Phoenix - Harry Potter, Book 5.m4b")
	wantLegacyTitleOnly := filepath.Join(root, "J.K. Rowling", "Harry Potter and the Order of the Phoenix", "Harry Potter and the Order of the Phoenix.m4b")

	if !containsPath(paths, wantNew) {
		t.Fatalf("candidateLibraryPaths missing new layout path: %s", wantNew)
	}
	if !containsPath(paths, wantLegacySeries) {
		t.Fatalf("candidateLibraryPaths missing legacy series path: %s", wantLegacySeries)
	}
	if !containsPath(paths, wantLegacyTitleOnly) {
		t.Fatalf("candidateLibraryPaths missing legacy title path: %s", wantLegacyTitleOnly)
	}
}

func TestReconcileBookFromLibraryMarksMissingCompleteAsNew(t *testing.T) {
	tmp := t.TempDir()
	book := &database.Book{
		ID:       42,
		ASIN:     "B000TEST01",
		Title:    "Missing File Book",
		Author:   "Test Author",
		Status:   database.BookStatusComplete,
		FilePath: filepath.Join(tmp, "missing.m4b"),
		FileSize: 123,
	}

	db := &reconcileMockDB{}
	changed, err := reconcileBookFromLibrary(context.Background(), db, book, tmp)
	if err != nil {
		t.Fatalf("reconcileBookFromLibrary() error = %v", err)
	}
	if !changed {
		t.Fatal("reconcileBookFromLibrary() changed = false, want true")
	}
	if db.upserted == nil {
		t.Fatal("expected book to be upserted")
	}
	if db.upserted.Status != database.BookStatusNew {
		t.Fatalf("book status = %q, want %q", db.upserted.Status, database.BookStatusNew)
	}
	if db.upserted.FilePath != "" {
		t.Fatalf("book file path = %q, want empty", db.upserted.FilePath)
	}
	if db.upserted.FileSize != 0 {
		t.Fatalf("book file size = %d, want 0", db.upserted.FileSize)
	}
}

func TestBuildASINFileIndexExtractsASINFromFilename(t *testing.T) {
	files := map[string]int64{
		filepath.Join("root", "pirateaba", "Hell's Wardens B0DCCZ5MG2 [us]", "Hell's Wardens The Wandering Inn, Book 14 - The Wandering Inn 14 B0DCCZ5MG2 [us].m4b"): 100,
		filepath.Join("root", "misc", "not-a-book.txt"): 10,
	}

	index := buildASINFileIndex(files)
	if got := index["B0DCCZ5MG2"]; got == "" {
		t.Fatalf("buildASINFileIndex() missing ASIN key %q", "B0DCCZ5MG2")
	}
}

func TestBuildASINFileIndexExtractsASINFromFolderOnly(t *testing.T) {
	// File has a plain name with no ASIN; the ASIN is only in the parent folder name.
	// This is the Audnexus.bundle pattern: "Title B0XXXXXXXXXX [us]/Title.m4b"
	folderASINPath := filepath.Join("root", "Author Name", "Some Title B0FOLDER01 [us]", "Some Title.m4b")
	files := map[string]int64{
		folderASINPath: 500,
	}

	index := buildASINFileIndex(files)
	if got := index["B0FOLDER01"]; got == "" {
		t.Fatalf("buildASINFileIndex() should find ASIN in folder name but got empty; path=%q", folderASINPath)
	}
	if index["B0FOLDER01"] != folderASINPath {
		t.Fatalf("buildASINFileIndex() path = %q, want %q", index["B0FOLDER01"], folderASINPath)
	}
}

func TestExtractASINFromPathPrefersFilenameOverFolder(t *testing.T) {
	// When both filename and folder contain ASINs, filename wins.
	path := filepath.Join("root", "Author", "Title B0FOLDER01 [us]", "Title B0FILENA01.m4b")
	got := extractASINFromPath(path)
	if got != "B0FILENA01" {
		t.Fatalf("extractASINFromPath() = %q, want %q (filename should take priority)", got, "B0FILENA01")
	}
}

func TestExtractASINFromPathMatchesISBN10(t *testing.T) {
	// The Audible API sometimes returns ISBN-10 (10 digits) instead of Audible ASIN.
	// The organizer writes whatever the API returns, so we need to match ISBN-10s too.
	path := filepath.Join("root", "Author Name", "Some Title 1774246864 [us]", "Some Title.m4b")
	got := extractASINFromPath(path)
	if got != "1774246864" {
		t.Fatalf("extractASINFromPath() = %q, want %q (should extract ISBN-10 from folder)", got, "1774246864")
	}
}

func TestExtractASINFromPathMatchesISBN10WithX(t *testing.T) {
	// Some ISBN-10 values end with 'X' (a checksum digit). We need to match those too.
	path := filepath.Join("root", "Author Name", "Some Title 103940474X [us]", "Some Title.m4b")
	got := extractASINFromPath(path)
	if got != "103940474X" {
		t.Fatalf("extractASINFromPath() = %q, want %q (should extract ISBN-10 with X)", got, "103940474X")
	}
}

// TestExtractASINFromPathIgnoresBWordFalsePositives guards the digit filter in
// isLikelyRealASIN. The regex alternative for Audible ASINs is "B" followed by
// 9 alphanumeric characters; without a digit-presence check it will happily
// match English words like BRIGHTNESS or BLOODLINES (both 10 letters starting
// with B). Real Audible ASINs always contain at least one digit, so the
// extractor should skip pseudo-matches and keep walking. Here the real
// identifier is the ISBN-10 1501966235 in the same folder name — we expect
// that to win, not the leading word "Brightness".
func TestExtractASINFromPathIgnoresBWordFalsePositives(t *testing.T) {
	path := filepath.Join("root", "Guy Gavriel Kay", "A Brightness Long Ago 1501966235 [us]", "A Brightness Long Ago 1501966235 [us].m4b")
	got := extractASINFromPath(path)
	if got != "1501966235" {
		t.Fatalf("extractASINFromPath() = %q, want %q (must skip the B-word 'Brightness')", got, "1501966235")
	}
}

// TestExtractASINFromPathReturnsEmptyWhenOnlyBWordPresent covers the case
// where a folder name contains a B-prefixed English word but no real ASIN /
// ISBN at all. Earlier behavior would wrongly return the uppercased word; new
// behavior should return "" so the caller can take its own missing-ASIN path.
func TestExtractASINFromPathReturnsEmptyWhenOnlyBWordPresent(t *testing.T) {
	path := filepath.Join("root", "Some Author", "Bloodlines [us]", "Bloodlines.m4b")
	got := extractASINFromPath(path)
	if got != "" {
		t.Fatalf("extractASINFromPath() = %q, want \"\" (no real ASIN, just the word 'Bloodlines')", got)
	}
}

// TestIsLikelyRealASIN exercises the digit-presence helper directly so the
// filter stays correct even if extractASINFromPath grows new call sites.
func TestIsLikelyRealASIN(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"B088C4DBYP", true},  // real Audible ASIN
		{"B0DCCZ5MG2", true},  // real Audible ASIN
		{"BRIGHTNESS", false}, // English word, no digits
		{"BLOODLINES", false}, // English word, no digits
		{"BOUNDARIES", false}, // another B-word for good measure
		{"1501966235", true},  // ISBN-10
		{"103940474X", true},  // ISBN-10 with X checksum
		{"9780143127550", true}, // ISBN-13
	}
	for _, c := range cases {
		if got := isLikelyRealASIN(c.in); got != c.want {
			t.Errorf("isLikelyRealASIN(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestBuildASINIndexExtractsISBN10FromFolder(t *testing.T) {
	// ISBN-10 in folder name should be indexed like any ASIN.
	isbnPath := filepath.Join("root", "Author", "Book Title 0593393864 [us]", "Book Title.m4b")
	files := map[string]int64{
		isbnPath: 1000,
	}

	index := buildASINFileIndex(files)
	if got := index["0593393864"]; got == "" {
		t.Fatalf("buildASINFileIndex() should find ISBN-10 but got empty; path=%q", isbnPath)
	}
	if index["0593393864"] != isbnPath {
		t.Fatalf("buildASINFileIndex() path = %q, want %q", index["0593393864"], isbnPath)
	}
}

func TestBuildASINFileIndexPicksFirstSortedPathForSameASIN(t *testing.T) {
	root := filepath.Join("root", "Author", "Some Book B0ABCDEF12 [us]")
	first := filepath.Join(root, "01 - One.mp3")
	second := filepath.Join(root, "25 - Twenty-Five.mp3")

	files := map[string]int64{
		second: 100,
		first:  200,
	}

	index := buildASINFileIndex(files)
	if got := index["B0ABCDEF12"]; got != first {
		t.Fatalf("buildASINFileIndex() path = %q, want %q", got, first)
	}
}

func TestFindBestFileForBookPrefersASINMatch(t *testing.T) {
	root := filepath.Join("root")
	asinFile := filepath.Join(root, "pirateaba", "Hell's Wardens B0DCCZ5MG2 [us]", "Hell's Wardens The Wandering Inn, Book 14 - The Wandering Inn 14 B0DCCZ5MG2 [us].m4b")
	otherFile := filepath.Join(root, "pirateaba", "Something Else", "Unrelated.m4b")

	discovered := map[string]int64{
		asinFile:  12345,
		otherFile: 111,
	}

	book := &database.Book{
		ASIN:   "B0DCCZ5MG2",
		Title:  "Hell's Wardens",
		Author: "pirateaba",
		Status: database.BookStatusNew,
	}

	matchedPath, matchedSize, matchMethod := findBestFileForBook(context.Background(), book, root, discovered, buildASINFileIndex(discovered))
	if matchedPath != asinFile {
		t.Fatalf("findBestFileForBook() path = %q, want %q", matchedPath, asinFile)
	}
	if matchedSize != 12345 {
		t.Fatalf("findBestFileForBook() size = %d, want %d", matchedSize, 12345)
	}
	if matchMethod != "asin_path" {
		t.Fatalf("findBestFileForBook() matchMethod = %q, want %q", matchMethod, "asin_path")
	}
}

func TestFindBestFileForBookMatchesISBN10WithX(t *testing.T) {
	root := filepath.Join("root")
	isbnXFile := filepath.Join(root, "Author", "Great Book 103940474X [us]", "Great Book.m4b")
	discovered := map[string]int64{
		isbnXFile: 12345,
	}

	book := &database.Book{
		ASIN:   "103940474X",
		Title:  "Great Book",
		Author: "Author",
		Status: database.BookStatusNew,
	}

	matchedPath, matchedSize, matchMethod := findBestFileForBook(context.Background(), book, root, discovered, buildASINFileIndex(discovered))
	if matchedPath != isbnXFile {
		t.Fatalf("findBestFileForBook() path = %q, want %q", matchedPath, isbnXFile)
	}
	if matchedSize != 12345 {
		t.Fatalf("findBestFileForBook() size = %d, want %d", matchedSize, 12345)
	}
	if matchMethod != "asin_path" {
		t.Fatalf("findBestFileForBook() matchMethod = %q, want %q", matchMethod, "asin_path")
	}
}

func TestFindBestFileForBookKeepsStoredDirectoryForChapterSplit(t *testing.T) {
	root := filepath.Join("root")
	bookDir := filepath.Join(root, "Author", "Some Book B0ABCDEF12 [us]")
	chapterOne := filepath.Join(bookDir, "01 - One.mp3")
	chapterTwo := filepath.Join(bookDir, "25 - Twenty-Five.mp3")

	discovered := map[string]int64{
		chapterTwo: 200,
		chapterOne: 100,
	}

	book := &database.Book{
		ASIN:     "B0ABCDEF12",
		Title:    "Some Book",
		Author:   "Author",
		FilePath: bookDir,
		Status:   database.BookStatusComplete,
	}

	matchedPath, matchedSize, matchMethod := findBestFileForBook(context.Background(), book, root, discovered, buildASINFileIndex(discovered))
	if matchedPath != bookDir {
		t.Fatalf("findBestFileForBook() path = %q, want %q", matchedPath, bookDir)
	}
	if matchedSize != 300 {
		t.Fatalf("findBestFileForBook() size = %d, want %d", matchedSize, 300)
	}
	if matchMethod != "stored_path" {
		t.Fatalf("findBestFileForBook() matchMethod = %q, want %q", matchMethod, "stored_path")
	}
}

func TestFindBestFileForBookPromotesStoredChapterFileToDirectory(t *testing.T) {
	root := filepath.Join("root")
	bookDir := filepath.Join(root, "Author", "Some Book B0ABCDEF12 [us]")
	chapterOne := filepath.Join(bookDir, "01 - One.mp3")
	chapterTwo := filepath.Join(bookDir, "25 - Twenty-Five.mp3")

	discovered := map[string]int64{
		chapterOne: 100,
		chapterTwo: 200,
	}

	book := &database.Book{
		ASIN:     "B0ABCDEF12",
		Title:    "Some Book",
		Author:   "Author",
		FilePath: chapterTwo,
		Status:   database.BookStatusComplete,
	}

	matchedPath, matchedSize, matchMethod := findBestFileForBook(context.Background(), book, root, discovered, buildASINFileIndex(discovered))
	if matchedPath != bookDir {
		t.Fatalf("findBestFileForBook() path = %q, want %q", matchedPath, bookDir)
	}
	if matchedSize != 300 {
		t.Fatalf("findBestFileForBook() size = %d, want %d", matchedSize, 300)
	}
	if matchMethod != "stored_path" {
		t.Fatalf("findBestFileForBook() matchMethod = %q, want %q", matchMethod, "stored_path")
	}
}

func TestFuzzyMatchRejectsTitleFoundOnlyInChapterTrack(t *testing.T) {
	root := filepath.Join("root")
	bookDir := filepath.Join(root, "Dennis E. Taylor", "Bobiverse", "Bobiverse 3 - All These Worlds")
	discovered := map[string]int64{
		filepath.Join(bookDir, "001 - Intro.m4a"):                        10,
		filepath.Join(bookDir, "002 - Chapter 01 - Face-Off.m4a"):        20,
		filepath.Join(bookDir, "003 - Chapter 02 - We've Lost.m4a"):      30,
		filepath.Join(bookDir, "004 - Chapter 03 - Trouble Brewing.m4a"): 40,
		filepath.Join(bookDir, "005 - Chapter 04 - Attitude.m4a"):        50,
		filepath.Join(bookDir, "006 - Chapter 05 - Bushwacked.m4a"):      60,
		filepath.Join(bookDir, "031 - Chapter 30 - Armageddon.m4a"):      70,
		filepath.Join(bookDir, "078 - Outro.m4a"):                        80,
	}
	book := &database.Book{
		Title:  "Armageddon",
		Author: "Travis Bagwell",
	}

	path, size, ok := fuzzyMatchDiscoveredFile(book, discovered)
	if ok || path != "" || size != 0 {
		t.Fatalf("fuzzyMatchDiscoveredFile() = (%q, %d, %v), want no match", path, size, ok)
	}
}

func TestFuzzyMatchTreatsChapterDirectoryAsSingleBookCandidate(t *testing.T) {
	root := filepath.Join("root")
	bookDir := filepath.Join(root, "Dennis E. Taylor", "Bobiverse", "Bobiverse 3 - All These Worlds")
	discovered := map[string]int64{
		filepath.Join(bookDir, "001 - Intro.m4a"):                        10,
		filepath.Join(bookDir, "002 - Chapter 01 - Face-Off.m4a"):        20,
		filepath.Join(bookDir, "003 - Chapter 02 - We've Lost.m4a"):      30,
		filepath.Join(bookDir, "004 - Chapter 03 - Trouble Brewing.m4a"): 40,
		filepath.Join(bookDir, "005 - Chapter 04 - Attitude.m4a"):        50,
		filepath.Join(bookDir, "006 - Chapter 05 - Bushwacked.m4a"):      60,
		filepath.Join(bookDir, "031 - Chapter 30 - Armageddon.m4a"):      70,
		filepath.Join(bookDir, "078 - Outro.m4a"):                        80,
	}
	book := &database.Book{
		Title:  "All These Worlds",
		Author: "Dennis E. Taylor",
	}

	path, size, ok := fuzzyMatchDiscoveredFile(book, discovered)
	if !ok {
		t.Fatal("fuzzyMatchDiscoveredFile() did not match chapter directory")
	}
	if path != bookDir {
		t.Fatalf("fuzzyMatchDiscoveredFile() path = %q, want %q", path, bookDir)
	}
	if size != 360 {
		t.Fatalf("fuzzyMatchDiscoveredFile() size = %d, want %d", size, 360)
	}
}

func TestFuzzyMatchKeepsStandaloneBooksInSharedDirectory(t *testing.T) {
	root := filepath.Join("root", "Flat Library")
	armageddon := filepath.Join(root, "Armageddon.m4b")
	discovered := map[string]int64{
		armageddon: 100,
		filepath.Join(root, "All These Worlds.m4b"):  200,
		filepath.Join(root, "Project Hail Mary.m4b"): 300,
	}
	book := &database.Book{
		Title:  "Armageddon",
		Author: "Travis Bagwell",
	}

	path, size, ok := fuzzyMatchDiscoveredFile(book, discovered)
	if !ok {
		t.Fatal("fuzzyMatchDiscoveredFile() did not match standalone shared-directory book")
	}
	if path != armageddon || size != 100 {
		t.Fatalf("fuzzyMatchDiscoveredFile() = (%q, %d), want (%q, %d)", path, size, armageddon, 100)
	}
}

func TestExplicitChapterFilenameRequiresChapterNumber(t *testing.T) {
	tests := []struct {
		filename string
		want     bool
	}{
		{"031 - Chapter 30 - Armageddon.m4a", true},
		{"Chapter IV - The Return.mp3", true},
		{"Chap 07 - Arrival.m4a", true},
		{"The Final Chapter.m4b", false},
		{"Chapterhouse Dune.m4b", false},
		{"My Chapter in History.m4b", false},
	}

	for _, tt := range tests {
		if got := isExplicitChapterFilename(tt.filename); got != tt.want {
			t.Errorf("isExplicitChapterFilename(%q) = %v, want %v", tt.filename, got, tt.want)
		}
	}
}

func TestFuzzyMatchRejectsChapterCollisionBelowDirectoryThreshold(t *testing.T) {
	root := filepath.Join("root")
	bookDir := filepath.Join(root, "Unrelated Author", "Mixed Tracks")
	discovered := map[string]int64{
		filepath.Join(bookDir, "001 - Intro.m4a"):                   10,
		filepath.Join(bookDir, "002 - Chapter 01 - Beginning.m4a"):  20,
		filepath.Join(bookDir, "003 - Interlude.m4a"):               30,
		filepath.Join(bookDir, "004 - Chapter 30 - Armageddon.m4a"): 40,
		filepath.Join(bookDir, "005 - Outro.m4a"):                   50,
	}
	book := &database.Book{
		Title:  "Armageddon",
		Author: "Travis Bagwell",
	}

	path, size, ok := fuzzyMatchDiscoveredFile(book, discovered)
	if ok || path != "" || size != 0 {
		t.Fatalf("fuzzyMatchDiscoveredFile() = (%q, %d, %v), want no match", path, size, ok)
	}
}

func TestFuzzyMatchDoesNotClassifyStandaloneFinalChapterAsTrack(t *testing.T) {
	root := filepath.Join("root", "Flat Library")
	finalChapter := filepath.Join(root, "The Final Chapter.m4b")
	discovered := map[string]int64{
		finalChapter:                                100,
		filepath.Join(root, "Another Book.m4b"):     200,
		filepath.Join(root, "Third Standalone.m4b"): 300,
	}
	book := &database.Book{Title: "The Final Chapter"}

	path, size, ok := fuzzyMatchDiscoveredFile(book, discovered)
	if !ok || path != finalChapter || size != 100 {
		t.Fatalf("fuzzyMatchDiscoveredFile() = (%q, %d, %v), want (%q, %d, true)", path, size, ok, finalChapter, 100)
	}
}

func TestReconcileExistingAudiobookFilesIgnoresUnmatchedFiles(t *testing.T) {
	tmp := t.TempDir()

	// Create one valid ASIN path and one file with no identifier.
	asinPath := filepath.Join(tmp, "Author", "Some Book B0ASIN0001 [us]", "Some Book.m4b")
	noAsinPath := filepath.Join(tmp, "Author", "Other Book", "Other Book.m4b")
	if err := os.MkdirAll(filepath.Dir(asinPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(noAsinPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(asinPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(noAsinPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	db := &reconcileMockDB{
		books: []database.Book{{
			ASIN:   "B0ASIN0001",
			Title:  "Some Book",
			Author: "Author",
			Status: database.BookStatusNew,
		}},
	}

	reconciled, err := reconcileExistingAudiobookFilesWithProgress(context.Background(), db, tmp, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reconciled != 1 {
		t.Fatalf("reconciled = %d, want %d", reconciled, 1)
	}
	if db.upserted == nil {
		t.Fatalf("expected book to be upserted")
	}
	if db.upserted.ASIN != "B0ASIN0001" {
		t.Fatalf("upserted ASIN = %q, want %q", db.upserted.ASIN, "B0ASIN0001")
	}
}

func TestReconcileExistingAudiobookFilesFailsFastOnWalkError(t *testing.T) {
	originalWalkDir := walkDir
	walkDir = func(root string, fn fs.WalkDirFunc) error {
		return fn(filepath.Join(root, "blocked"), nil, filepath.ErrBadPattern)
	}
	defer func() {
		walkDir = originalWalkDir
	}()

	db := &reconcileMockDB{
		books: []database.Book{{
			ASIN:   "B0ASIN0002",
			Title:  "Some Book",
			Author: "Author",
			Status: database.BookStatusNew,
		}},
	}

	reconciled, err := reconcileExistingAudiobookFilesWithProgress(context.Background(), db, t.TempDir(), nil)
	if err == nil {
		t.Fatal("expected walk error")
	}
	if reconciled != 0 {
		t.Fatalf("reconciled = %d, want 0", reconciled)
	}
	if db.upserted != nil {
		t.Fatalf("unexpected upsert on walk error: %+v", db.upserted)
	}
}

func TestExtractASINFromPathMatchesISBN13(t *testing.T) {
	// ISBN-13 should be recognized from folders (and treated like an ASIN).
	path := filepath.Join("root", "Author Name", "Some Title 9780143127550 [us]", "Some Title.m4b")
	got := extractASINFromPath(path)
	if got != "9780143127550" {
		t.Fatalf("extractASINFromPath() = %q, want %q (should extract ISBN-13 from folder)", got, "9780143127550")
	}
}

func TestExtractASINFromPathMatchesASINInFilename(t *testing.T) {
	// ASIN in filename should be found even when the folder name doesn't contain an identifier.
	path := filepath.Join("root", "Author", "Some Title", "Some Title B0FILE0001.m4b")
	got := extractASINFromPath(path)
	if got != "B0FILE0001" {
		t.Fatalf("extractASINFromPath() = %q, want %q (should extract ASIN from filename)", got, "B0FILE0001")
	}
}

func TestFormatCountMap(t *testing.T) {
	tests := []struct {
		counts map[string]int
		want   string
	}{
		{
			counts: map[string]int{"warning": 2, "error": 1, "success": 5},
			want:   "error=1,success=5,warning=2",
		},
		{
			counts: map[string]int{"completed": 10},
			want:   "completed=10",
		},
		{
			counts: map[string]int{"zero": 0, "nonzero": 3},
			want:   "nonzero=3",
		},
		{
			counts: map[string]int{},
			want:   "none",
		},
		{
			counts: map[string]int{"a": 0, "b": 0, "c": 0},
			want:   "none",
		},
	}

	for _, tt := range tests {
		got := formatCountMap(tt.counts)
		if got != tt.want {
			t.Fatalf("formatCountMap(%v) = %q, want %q", tt.counts, got, tt.want)
		}
	}
}

func containsPath(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}

type reconcileMockDB struct {
	upserted *database.Book
	books    []database.Book
}

func (m *reconcileMockDB) EnqueueAutomaticDownload(ctx context.Context, item *database.DownloadQueue) (bool, error) { return false, nil }
func (m *reconcileMockDB) PrepareDownloadExclusion(ctx context.Context, ids []int64, token string, expires time.Time) (*database.ExclusionPreview, error) { return nil, nil }
func (m *reconcileMockDB) FinishDownloadExclusion(ctx context.Context, token string, apply, remove bool) (int, error) { return 0, nil }
func (m *reconcileMockDB) RestoreAutomaticDownloads(ctx context.Context, ids []int64) ([]int64, error) { return nil, nil }

func (m *reconcileMockDB) ListBooks(ctx context.Context, filter database.BookFilter) ([]database.Book, int, error) {
	if m.books == nil {
		return nil, 0, nil
	}
	return m.books, len(m.books), nil
}

func (m *reconcileMockDB) Close() error                    { return nil }
func (m *reconcileMockDB) Migrate() error                  { return nil }
func (m *reconcileMockDB) Reset(ctx context.Context) error { return nil }
func (m *reconcileMockDB) GetBook(ctx context.Context, id int64) (*database.Book, error) {
	return nil, nil
}
func (m *reconcileMockDB) GetBookByASIN(ctx context.Context, asin string) (*database.Book, error) {
	return nil, nil
}
func (m *reconcileMockDB) UpsertBook(ctx context.Context, book *database.Book) error {
	copyBook := *book
	m.upserted = &copyBook
	return nil
}
func (m *reconcileMockDB) UpsertBookFromSync(ctx context.Context, book *database.Book, status *database.BookStatus) error {
	return m.UpsertBook(ctx, book)
}
func (m *reconcileMockDB) ReconcileBookFile(ctx context.Context, book *database.Book, status database.BookStatus, path string, size int64) (bool, error) {
	copyBook := *book
	copyBook.Status, copyBook.FilePath, copyBook.FileSize = status, path, size
	m.upserted = &copyBook
	return true, nil
}
func (m *reconcileMockDB) CountBooksByStatus(ctx context.Context) (map[database.BookStatus]int, error) {
	return nil, nil
}
func (m *reconcileMockDB) UpdateBookStatus(ctx context.Context, id int64, status database.BookStatus) error {
	return nil
}
func (m *reconcileMockDB) UpdateBookPlexInfo(ctx context.Context, id int64, plexRatingKey, plexTitle string) error {
	return nil
}
func (m *reconcileMockDB) UpdateBookMediaServerInfo(ctx context.Context, id int64, serverID, serverTitle string) error {
	return nil
}
func (m *reconcileMockDB) DeleteBook(ctx context.Context, id int64) error { return nil }
func (m *reconcileMockDB) EnqueueDownload(ctx context.Context, item *database.DownloadQueue) error {
	return nil
}
func (m *reconcileMockDB) GetNextPendingDownload(ctx context.Context) (*database.DownloadQueue, error) {
	return nil, nil
}
func (m *reconcileMockDB) GetNextPendingDownloadForAccounts(ctx context.Context, filter database.DownloadAccountFilter) (*database.DownloadQueue, error) {
	return nil, nil
}
func (m *reconcileMockDB) RequeueRateLimitedDownload(ctx context.Context, item *database.DownloadQueue, reason string) error {
	return nil
}
func (m *reconcileMockDB) UpdateDownload(ctx context.Context, item *database.DownloadQueue) error {
	return nil
}
func (m *reconcileMockDB) ListDownloads(ctx context.Context, status *database.DownloadStatus) ([]database.DownloadQueue, error) {
	return nil, nil
}
func (m *reconcileMockDB) CancelDownload(ctx context.Context, id int64) error   { return nil }
func (m *reconcileMockDB) RetryDownload(ctx context.Context, id int64) error    { return nil }
func (m *reconcileMockDB) RetryAllDownloads(ctx context.Context) (int64, error) { return 0, nil }
func (m *reconcileMockDB) CreateSync(ctx context.Context, sync *database.SyncHistory) error {
	return nil
}
func (m *reconcileMockDB) UpdateSync(ctx context.Context, sync *database.SyncHistory) error {
	return nil
}
func (m *reconcileMockDB) GetLastSync(ctx context.Context) (*database.SyncHistory, error) {
	return nil, nil
}
func (m *reconcileMockDB) GetSetting(ctx context.Context, key string) (string, error) { return "", nil }
func (m *reconcileMockDB) SetSetting(ctx context.Context, key, value string) error    { return nil }
func (m *reconcileMockDB) GetActiveDevice(ctx context.Context) (*database.Device, error) {
	return nil, nil
}
func (m *reconcileMockDB) SaveDevice(ctx context.Context, device *database.Device) error { return nil }
func (m *reconcileMockDB) ListDevices(ctx context.Context) ([]database.Device, error) {
	return nil, nil
}
func (m *reconcileMockDB) DeleteDevice(ctx context.Context, id int64) error { return nil }
func (m *reconcileMockDB) CreateAudibleAccount(ctx context.Context, a *database.AudibleAccount) error {
	return nil
}
func (m *reconcileMockDB) GetAudibleAccount(ctx context.Context, id string) (*database.AudibleAccount, error) {
	return nil, nil
}
func (m *reconcileMockDB) GetAudibleAccountByCustomerID(ctx context.Context, customerID string) (*database.AudibleAccount, error) {
	return nil, nil
}
func (m *reconcileMockDB) ListAudibleAccounts(ctx context.Context) ([]database.AudibleAccount, error) {
	return nil, nil
}
func (m *reconcileMockDB) ListEnabledAudibleAccounts(ctx context.Context) ([]database.AudibleAccount, error) {
	return nil, nil
}
func (m *reconcileMockDB) UpdateAudibleAccount(ctx context.Context, a *database.AudibleAccount) error {
	return nil
}
func (m *reconcileMockDB) DeleteAudibleAccount(ctx context.Context, id string) error { return nil }
func (m *reconcileMockDB) SetBookAccount(ctx context.Context, asin, accountID string) error {
	return nil
}
func (m *reconcileMockDB) GetBookAccount(ctx context.Context, asin string) (string, error) {
	return "", nil
}
func (m *reconcileMockDB) ReplaceBookAccounts(ctx context.Context, asin string, accountIDs []string) error {
	return nil
}
func (m *reconcileMockDB) GetBookAccountsForASINs(ctx context.Context, asins []string) (map[string][]string, error) {
	return map[string][]string{}, nil
}
func (m *reconcileMockDB) ListASINsForAccount(ctx context.Context, accountID string) ([]string, error) {
	return nil, nil
}

// Library destinations + book destinations (introduced PR-B). Test mock
// returns zero values; tests that exercise these methods will replace the
// mock with a richer fake.
func (m *reconcileMockDB) CreateLibraryDestination(ctx context.Context, d *database.LibraryDestination) error {
	return nil
}
func (m *reconcileMockDB) GetLibraryDestination(ctx context.Context, id string) (*database.LibraryDestination, error) {
	return nil, nil
}
func (m *reconcileMockDB) ListLibraryDestinations(ctx context.Context) ([]database.LibraryDestination, error) {
	return nil, nil
}
func (m *reconcileMockDB) ListEnabledLibraryDestinations(ctx context.Context) ([]database.LibraryDestination, error) {
	return nil, nil
}
func (m *reconcileMockDB) UpdateLibraryDestination(ctx context.Context, d *database.LibraryDestination) error {
	return nil
}
func (m *reconcileMockDB) DeleteLibraryDestination(ctx context.Context, id string) error {
	return nil
}
func (m *reconcileMockDB) UpsertBookDestination(ctx context.Context, bd *database.BookDestination) error {
	return nil
}
func (m *reconcileMockDB) GetBookDestinations(ctx context.Context, bookID int64) ([]database.BookDestination, error) {
	return nil, nil
}
func (m *reconcileMockDB) GetBookDestination(ctx context.Context, bookID int64, destID string) (*database.BookDestination, error) {
	return nil, nil
}
func (m *reconcileMockDB) ListBookDestinationsBy(ctx context.Context, destID string, state *database.BookDestinationSyncState) ([]database.BookDestination, error) {
	return nil, nil
}

// Auth interface stubs — reconcile never touches them.
func (m *reconcileMockDB) GetUserByUsername(ctx context.Context, u string) (*database.User, error) { return nil, nil }
func (m *reconcileMockDB) GetUserByID(ctx context.Context, id int64) (*database.User, error)      { return nil, nil }
func (m *reconcileMockDB) GetFirstUser(ctx context.Context) (*database.User, error)               { return nil, nil }
func (m *reconcileMockDB) GetUserByOIDC(ctx context.Context, issuer, subject string) (*database.User, error) {
	return nil, nil
}
func (m *reconcileMockDB) CountUsers(ctx context.Context) (int, error)                            { return 0, nil }
func (m *reconcileMockDB) UpsertUser(ctx context.Context, u *database.User) error                 { return nil }
func (m *reconcileMockDB) RotateUserIdentifier(ctx context.Context, id int64, ident string) error { return nil }
func (m *reconcileMockDB) DeleteUser(ctx context.Context, id int64) error                         { return nil }
func (m *reconcileMockDB) CreateSession(ctx context.Context, sess *database.Session) error        { return nil }
func (m *reconcileMockDB) GetSession(ctx context.Context, token string) (*database.Session, error) { return nil, nil }
func (m *reconcileMockDB) TouchSession(ctx context.Context, token string, t time.Time) error      { return nil }
func (m *reconcileMockDB) DeleteSession(ctx context.Context, token string) error                  { return nil }
func (m *reconcileMockDB) DeleteSessionsForUser(ctx context.Context, userID int64) error          { return nil }
func (m *reconcileMockDB) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) { return 0, nil }

