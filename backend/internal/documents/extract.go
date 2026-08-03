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

	// docxMaxCompressionRatio rejects a DOCX, before any decompression is
	// attempted, if the zip central directory's declared total uncompressed
	// size exceeds the file's actual on-disk (compressed) byte count by more
	// than this ratio. This is a second, independent metadata-only guard
	// alongside docxMaxDeclaredUncompressedBytes.
	//
	// Why it's needed: docxMaxDeclaredUncompressedBytes only bounds a zip
	// that honestly declares a huge uncompressed size. The decompression
	// library actually used (lu4p/cat) never cross-validates the declared
	// size against what it actually decompresses — it unconditionally reads
	// the full decompressed content regardless of what either guard found.
	// So a zip crafted to *under*-report its declared uncompressed size (small
	// declared size, real content much larger) would sail past that check
	// and straight into unbounded decompression. A declared-to-compressed
	// ratio this far out of proportion — a handful of on-disk bytes claiming
	// to expand to many times that — is a strong tell of exactly that kind
	// of dishonest zip, so rejecting it here raises the bar meaningfully,
	// combined with the fact that the input bytes are already capped by the
	// caller's ~20-25MB upload size limit.
	//
	// Residual risk (explicitly NOT solved by this check, or by
	// docxMaxDeclaredUncompressedBytes, so don't read either as a complete
	// fix): lu4p/cat has no size-bounded decompression API of its own. A DOCX
	// that declares a *plausible* ratio relative to its compressed size (so
	// it passes both metadata guards) but is still large enough post-
	// decompression to be problematic — or one whose true decompressed
	// content quietly exceeds what its own metadata implies — is only caught
	// afterwards, by capExtractedText's post-decompression character cap.
	// That cap bounds the text we go on to store/return, but not the
	// transient memory lu4p/cat allocates while decompressing in the first
	// place. Fully closing that gap would require a size-bounded
	// decompression path, which is out of scope here (see Finding 2).
	docxMaxCompressionRatio = 100

	// maxExtractedChars is the cap on the number of characters (runes) in
	// extracted text, applied via capExtractedText to both DOCX and PDF
	// extraction. For DOCX it is a second, independent guard (defense-in-
	// depth against zip metadata that under-reports true uncompressed size,
	// see docxMaxCompressionRatio above); for PDF, which has no equivalent
	// upstream metadata to check before decompression, it is the only guard
	// against unbounded extracted text (Finding 1).
	maxExtractedChars = 5_000_000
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

// extractPDF extracts plain text from PDF bytes using ledongthuc/pdf, then
// applies the same character-count cap (capExtractedText) the DOCX path
// applies after its own decompression (Finding 1: PDF extraction previously
// had no equivalent cap at all, unlike DOCX).
func extractPDF(data []byte) (string, error) {
	return extractPDFWithCap(data, maxExtractedChars)
}

// extractPDFWithCap is extractPDF with the character cap taken as an
// explicit parameter — mirroring checkDocxDeclaredSize's maxBytes parameter
// — so tests can exercise the real PDF-parsing-plus-cap path against a small
// fixture using a tiny cap, rather than needing an actual multi-million-
// character PDF fixture on disk to prove the over-cap path fails.
func extractPDFWithCap(data []byte, maxChars int) (string, error) {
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

	return capExtractedText(buf.String(), maxChars)
}

// extractDOCX extracts plain text from DOCX bytes using lu4p/cat, guarded
// against a crafted DOCX zip-bombing into unbounded text by three layered
// checks, in order: the declared-size check and the compression-ratio check
// both run before cat.FromBytes performs any decompression/buffering
// (metadata only, see checkDocxDeclaredSize and docxMaxCompressionRatio's
// doc comments — including the residual risk the ratio check does not
// close); the character-count cap after extraction is a third, independent
// guard against either metadata check being fooled.
func extractDOCX(data []byte) (string, error) {
	if err := checkDocxDeclaredSize(data, docxMaxDeclaredUncompressedBytes); err != nil {
		return "", err
	}
	if err := checkDocxCompressionRatio(data, docxMaxCompressionRatio); err != nil {
		return "", err
	}

	text, err := cat.FromBytes(data)
	if err != nil {
		return "", fmt.Errorf("documents: extracting docx text: %w", err)
	}

	return capExtractedText(text, maxExtractedChars)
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

// checkDocxCompressionRatio inspects a DOCX's zip central directory
// (metadata only — no decompression) and rejects it if the sum of declared
// uncompressed entry sizes exceeds the file's actual (compressed) byte count
// by more than maxRatio. This runs alongside checkDocxDeclaredSize as a
// second, independent metadata-only guard — see docxMaxCompressionRatio's
// doc comment for why it's needed and what it does not fully close.
func checkDocxCompressionRatio(data []byte, maxRatio int64) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fmt.Errorf("documents: docx is not a valid zip container: %w", err)
	}

	var declaredUncompressed uint64
	for _, f := range zr.File {
		declaredUncompressed += f.UncompressedSize64
	}

	compressedSize := uint64(len(data))
	if compressedSize == 0 {
		return nil
	}

	if declaredUncompressed > compressedSize*uint64(maxRatio) {
		return fmt.Errorf(
			"documents: docx declared uncompressed size (%d bytes) is more than %dx its %d byte compressed size, exceeding the %dx suspicious-ratio cap (possible zip bomb)",
			declaredUncompressed, declaredUncompressed/compressedSize, compressedSize, maxRatio)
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
