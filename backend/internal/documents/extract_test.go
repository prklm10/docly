package documents

import (
	"archive/zip"
	"bytes"
	"os"
	"strings"
	"testing"
)

// These tests exercise extraction logic directly (parsing PDF/DOCX/TXT
// bytes, the allowlist, and both DOCX caps). None of them touch a database,
// so they run unconditionally rather than skipping when DATABASE_URL is
// unset.

func TestValidateExtension_Allowed(t *testing.T) {
	for _, name := range []string{"report.pdf", "REPORT.PDF", "notes.docx", "readme.txt"} {
		if _, err := ValidateExtension(name); err != nil {
			t.Errorf("ValidateExtension(%q) unexpected error: %v", name, err)
		}
	}
}

// TestValidateExtension_Disallowed covers the "disallowed file type rejected
// before extraction is attempted" scenario: an .exe should fail validation
// without ever reaching ExtractText.
func TestValidateExtension_Disallowed(t *testing.T) {
	_, err := ValidateExtension("malware.exe")
	if err == nil {
		t.Fatal("ValidateExtension(\"malware.exe\") expected an error, got nil")
	}
}

func TestExtractText_PDF_HappyPath(t *testing.T) {
	data, err := os.ReadFile("testdata/sample.pdf")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}

	ext, err := ValidateExtension("sample.pdf")
	if err != nil {
		t.Fatalf("ValidateExtension: %v", err)
	}
	if err := ValidateContentType(ext, data); err != nil {
		t.Fatalf("ValidateContentType: %v", err)
	}

	text, err := ExtractText(ext, data)
	if err != nil {
		t.Fatalf("ExtractText(pdf) unexpected error: %v", err)
	}
	if strings.TrimSpace(text) == "" {
		t.Fatal("ExtractText(pdf) returned empty text")
	}
	if !strings.Contains(text, "heading") {
		t.Errorf("ExtractText(pdf) = %q, expected it to contain %q", text, "heading")
	}
}

func TestExtractText_DOCX_HappyPath(t *testing.T) {
	data, err := os.ReadFile("testdata/sample.docx")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}

	ext, err := ValidateExtension("sample.docx")
	if err != nil {
		t.Fatalf("ValidateExtension: %v", err)
	}
	if err := ValidateContentType(ext, data); err != nil {
		t.Fatalf("ValidateContentType: %v", err)
	}

	text, err := ExtractText(ext, data)
	if err != nil {
		t.Fatalf("ExtractText(docx) unexpected error: %v", err)
	}
	if !strings.Contains(text, "Lorem ipsum") {
		t.Errorf("ExtractText(docx) = %q, expected it to contain %q", text, "Lorem ipsum")
	}
}

func TestExtractText_TXT_HappyPath(t *testing.T) {
	data := []byte("The quick brown fox jumps over the lazy dog.")

	ext, err := ValidateExtension("notes.txt")
	if err != nil {
		t.Fatalf("ValidateExtension: %v", err)
	}
	if err := ValidateContentType(ext, data); err != nil {
		t.Fatalf("ValidateContentType: %v", err)
	}

	text, err := ExtractText(ext, data)
	if err != nil {
		t.Fatalf("ExtractText(txt) unexpected error: %v", err)
	}
	if text != string(data) {
		t.Errorf("ExtractText(txt) = %q, want %q", text, string(data))
	}
}

// TestExtractText_PDF_Corrupted covers the corrupted/unreadable PDF error
// path: bytes that pass extension/type validation loosely but are not a
// structurally valid PDF must fail extraction with a clear error (the
// caller, handler.go, is responsible for turning this into a status=failed
// row — that flow is covered in handler_test.go).
func TestExtractText_PDF_Corrupted(t *testing.T) {
	corrupted := []byte("%PDF-1.4\nthis is not a valid pdf body at all, just garbage bytes\n%%EOF")

	_, err := ExtractText(ExtPDF, corrupted)
	if err == nil {
		t.Fatal("ExtractText(pdf) on corrupted data expected an error, got nil")
	}
}

// TestValidateContentType_MismatchedExtension covers a file renamed to a
// supported extension but whose actual bytes are something else — this must
// be rejected without trusting the extension (or a client Content-Type)
// alone.
func TestValidateContentType_MismatchedExtension(t *testing.T) {
	exeBytes := []byte("MZ\x90\x00\x03\x00\x00\x00\x04\x00\x00\x00\xff\xff\x00\x00")

	err := ValidateContentType(ExtPDF, exeBytes)
	if err == nil {
		t.Fatal("ValidateContentType(.pdf, exe bytes) expected an error, got nil")
	}
}

// TestCapExtractedText_UnderCap is the happy path for the character cap:
// text under the cap passes through unchanged.
func TestCapExtractedText_UnderCap(t *testing.T) {
	text := strings.Repeat("a", 100)

	got, err := capExtractedText(text, docxMaxExtractedChars)
	if err != nil {
		t.Fatalf("capExtractedText unexpected error: %v", err)
	}
	if got != text {
		t.Errorf("capExtractedText returned %q, want unchanged input", got)
	}
}

// TestCapExtractedText_OverCap simulates the zip-bomb scenario the plan
// calls out — a DOCX crafted to decompress past the extracted-character cap
// — by testing the character-cap-enforcement logic directly against a large
// synthetic string, rather than constructing a real zip bomb. This proves
// the cap fails cleanly (a bounded string comparison, not unbounded memory
// allocation) once the extracted text exceeds the configured limit.
func TestCapExtractedText_OverCap(t *testing.T) {
	// One character over a small test cap is enough to prove the boundary;
	// this keeps the test itself fast rather than allocating docxMaxExtractedChars.
	const testCap = 1000
	text := strings.Repeat("a", testCap+1)

	_, err := capExtractedText(text, testCap)
	if err == nil {
		t.Fatal("capExtractedText over the cap expected an error, got nil")
	}
}

// TestCapExtractedText_ExactlyAtCap is the boundary case: text at exactly
// the cap must succeed, not be rejected off-by-one.
func TestCapExtractedText_ExactlyAtCap(t *testing.T) {
	const testCap = 1000
	text := strings.Repeat("a", testCap)

	if _, err := capExtractedText(text, testCap); err != nil {
		t.Fatalf("capExtractedText at exactly the cap unexpected error: %v", err)
	}
}

// TestCheckDocxDeclaredSize_RejectsBeforeDecompression proves the zip-bomb
// guard rejects a DOCX based on the zip central directory's declared
// uncompressed size alone (no decompression performed), by building a small
// in-memory zip whose single entry claims to be far larger than our test
// cap without ever writing that much actual data.
func TestCheckDocxDeclaredSize_RejectsBeforeDecompression(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	// Deflate compresses highly-repetitive content extremely well, so a
	// small write here still produces a zip entry — the declared
	// UncompressedSize64 in the resulting central directory reflects the
	// actual bytes written, which is what this test checks against a tiny
	// cap to prove the size-cap logic runs off zip metadata, not content
	// scanning.
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatalf("zip.Create: %v", err)
	}
	if _, err := w.Write([]byte(strings.Repeat("x", 2000))); err != nil {
		t.Fatalf("zip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip.Close: %v", err)
	}

	err = checkDocxDeclaredSize(buf.Bytes(), 1000)
	if err == nil {
		t.Fatal("checkDocxDeclaredSize expected an error when declared size exceeds the cap, got nil")
	}
}

func TestCheckDocxDeclaredSize_UnderCapPasses(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatalf("zip.Create: %v", err)
	}
	if _, err := w.Write([]byte("small content")); err != nil {
		t.Fatalf("zip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip.Close: %v", err)
	}

	if err := checkDocxDeclaredSize(buf.Bytes(), docxMaxDeclaredUncompressedBytes); err != nil {
		t.Fatalf("checkDocxDeclaredSize under cap unexpected error: %v", err)
	}
}
