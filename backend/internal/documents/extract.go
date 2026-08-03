// Package documents implements document upload, server-side text
// extraction, and persistence of the resulting document row.
package documents

import (
	"archive/zip"
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/gabriel-vasile/mimetype"
	"github.com/ledongthuc/pdf"
	"github.com/lu4p/cat"
)

// Supported file extensions. These are the only file types the upload
// endpoint accepts.
const (
	ExtPDF  = ".pdf"
	ExtDOCX = ".docx"
	ExtTXT  = ".txt"
)

// allowedExtensions is the server-side allowlist of accepted file types,
// keyed by lower-cased extension. The client-sent Content-Type header is
// never trusted on its own (see ValidateContentType, which re-derives the
// type from the file's actual bytes via magic-number sniffing).
var allowedExtensions = map[string]bool{
	ExtPDF:  true,
	ExtDOCX: true,
	ExtTXT:  true,
}

const (
	// docxMaxDeclaredUncompressedBytes rejects a DOCX before any
	// decompression is attempted if the zip central directory declares more
	// total uncompressed content than this. This is the primary zip-bomb
	// defense: it inspects only the zip header metadata (no decompression),
	// so a crafted small-on-disk DOCX that claims to expand to gigabytes of
	// text is rejected before we ever call into the decompressing extractor.
	docxMaxDeclaredUncompressedBytes = 100 * 1024 * 1024 // 100MB

	// docxMaxExtractedChars is a second, independent cap applied to the
	// final extracted text after decompression, as defense-in-depth against
	// zip headers that under-report their true uncompressed size.
	docxMaxExtractedChars = 5_000_000
)

// ValidateExtension checks the filename's extension against the server-side
// allowlist (PDF, DOCX, TXT), returning the normalized (lower-cased)
// extension on success. This check is cheap and runs before any file bytes
// are read, so a disallowed type (e.g. .exe) is rejected before extraction
// — or even content sniffing — is attempted.
func ValidateExtension(filename string) (string, error) {
	ext := strings.ToLower(filepath.Ext(filename))
	if !allowedExtensions[ext] {
		return "", fmt.Errorf("documents: file type %q is not allowed (allowed: .pdf, .docx, .txt)", ext)
	}
	return ext, nil
}

// ValidateContentType sniffs the actual file type from its bytes (magic
// numbers), independent of any client-supplied Content-Type header, and
// confirms it matches the given (already extension-validated) file type.
// This guards against a file renamed to a supported extension but containing
// something else entirely.
func ValidateContentType(ext string, data []byte) error {
	detected := mimetype.Detect(data)
	if detected.Extension() != ext {
		return fmt.Errorf("documents: file content does not match its %q extension (detected %s)", ext, detected.String())
	}
	return nil
}

// ExtractText dispatches to the per-type extractor based on the (already
// validated) file extension and returns the plain text content.
func ExtractText(ext string, data []byte) (string, error) {
	switch ext {
	case ExtPDF:
		return extractPDF(data)
	case ExtDOCX:
		return extractDOCX(data)
	case ExtTXT:
		return extractTXT(data)
	default:
		return "", fmt.Errorf("documents: unsupported file extension %q", ext)
	}
}

// extractPDF extracts plain text from PDF bytes using ledongthuc/pdf.
func extractPDF(data []byte) (string, error) {
	reader, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("documents: opening pdf: %w", err)
	}

	textReader, err := reader.GetPlainText()
	if err != nil {
		return "", fmt.Errorf("documents: extracting pdf text: %w", err)
	}

	var buf bytes.Buffer
	if _, err := buf.ReadFrom(textReader); err != nil {
		return "", fmt.Errorf("documents: reading extracted pdf text: %w", err)
	}

	return buf.String(), nil
}

// extractDOCX extracts plain text from DOCX bytes using lu4p/cat, guarded
// against a crafted DOCX zip-bombing into unbounded text. The declared-size
// check runs before cat.FromBytes performs any decompression/buffering; the
// character-count cap after extraction is a second, independent guard.
func extractDOCX(data []byte) (string, error) {
	if err := checkDocxDeclaredSize(data, docxMaxDeclaredUncompressedBytes); err != nil {
		return "", err
	}

	text, err := cat.FromBytes(data)
	if err != nil {
		return "", fmt.Errorf("documents: extracting docx text: %w", err)
	}

	return capExtractedText(text, docxMaxExtractedChars)
}

// extractTXT reads TXT bytes directly, requiring valid UTF-8 text.
func extractTXT(data []byte) (string, error) {
	if !utf8.Valid(data) {
		return "", fmt.Errorf("documents: txt file is not valid utf-8")
	}
	return string(data), nil
}

// checkDocxDeclaredSize inspects a DOCX's zip central directory (metadata
// only — no decompression) and rejects it if the sum of declared
// uncompressed entry sizes exceeds maxBytes. This runs before any
// decompressing extraction is attempted, so a small-on-disk zip bomb is
// rejected without ever buffering its expanded content.
func checkDocxDeclaredSize(data []byte, maxBytes int64) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fmt.Errorf("documents: docx is not a valid zip container: %w", err)
	}

	var total uint64
	for _, f := range zr.File {
		total += f.UncompressedSize64
		if total > uint64(maxBytes) {
			return fmt.Errorf("documents: docx declared uncompressed content (%d bytes) exceeds the %d byte cap (possible zip bomb)", total, maxBytes)
		}
	}

	return nil
}

// capExtractedText enforces a hard cap on the number of characters (runes)
// in extracted text. It returns an error rather than silently truncating, so
// a document that exceeds the cap is never persisted as if it had been
// fully (but silently incompletely) extracted.
func capExtractedText(text string, maxChars int) (string, error) {
	if n := utf8.RuneCountInString(text); n > maxChars {
		return "", fmt.Errorf("documents: extracted text length %d exceeds the %d character cap", n, maxChars)
	}
	return text, nil
}
