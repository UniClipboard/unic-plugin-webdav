package webdav

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	docPath     = "SyncClipboard.json"
	fileDirPath = "file"

	docTypeText  = "Text"
	docTypeImage = "Image"

	mimeTextPlain = "text/plain"
	mimeImagePNG  = "image/png"

	// maxPayloadBytes matches the external-channel RPC 16 MiB budget.
	maxPayloadBytes = 16 << 20
	maxDocBytes     = 16<<20 + 64<<10
)

var (
	errUnsupportedDoc = errors.New("unsupported document type")
	errInvalidDoc     = errors.New("invalid document")
	errHashMismatch   = errors.New("data hash mismatch")
)

// syncDocument represents SyncClipboard.json (v3 fields for writing, plus
// legacy v2 "Clipboard"/"File" fallback on decode).
type syncDocument struct {
	Type             string `json:"type"`
	Text             string `json:"text"`
	HasData          bool   `json:"hasData"`
	DataName         string `json:"dataName,omitempty"`
	TransferDataHash string `json:"transferDataHash,omitempty"`

	// Legacy v2 fields accepted on inbound decode only.
	LegacyClipboard string `json:"Clipboard,omitempty"`
	LegacyFile      string `json:"File,omitempty"`
}

// normalizedDoc is a validated inbound SyncClipboard document.
type normalizedDoc struct {
	kind     string // docTypeText or docTypeImage
	text     string
	dataName string
	dataHash string // uppercase SHA-256 hex when present
	viewHash string // stable SHA-256 hex of this document
}

func makeTextDocument(text string) syncDocument {
	return syncDocument{
		Type:    docTypeText,
		Text:    text,
		HasData: false,
	}
}

func makeImageDocument(data []byte) (syncDocument, string) {
	sum := sha256.Sum256(data)
	hashHex := strings.ToUpper(hex.EncodeToString(sum[:]))
	name := "unic-" + strings.ToLower(hashHex[:16]) + ".png"
	return syncDocument{
		Type:             docTypeImage,
		Text:             name,
		HasData:          true,
		DataName:         name,
		TransferDataHash: hashHex,
	}, name
}

func parseSyncDocument(raw []byte) (normalizedDoc, error) {
	if len(raw) == 0 || len(raw) > maxDocBytes || !utf8.Valid(raw) {
		return normalizedDoc{}, errInvalidDoc
	}
	var doc syncDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return normalizedDoc{}, errInvalidDoc
	}
	docSum := sha256.Sum256(raw)
	viewHash := hex.EncodeToString(docSum[:])

	switch doc.Type {
	case docTypeText:
		text := doc.Text
		if text == "" && doc.LegacyClipboard != "" {
			text = doc.LegacyClipboard
		}
		if text == "" && !doc.HasData {
			return normalizedDoc{}, errInvalidDoc
		}
		if doc.HasData {
			// Externally stored text file under file/<dataName>.
			name, err := validateDataName(firstNonEmpty(doc.DataName, doc.LegacyFile, doc.Text))
			if err != nil {
				return normalizedDoc{}, err
			}
			return normalizedDoc{
				kind:     docTypeText,
				dataName: name,
				dataHash: strings.ToUpper(strings.TrimSpace(doc.TransferDataHash)),
				viewHash: viewHash,
			}, nil
		}
		return normalizedDoc{
			kind:     docTypeText,
			text:     text,
			viewHash: viewHash,
		}, nil

	case docTypeImage:
		name, err := validateDataName(firstNonEmpty(doc.DataName, doc.LegacyFile, doc.Text))
		if err != nil {
			return normalizedDoc{}, err
		}
		return normalizedDoc{
			kind:     docTypeImage,
			dataName: name,
			dataHash: strings.ToUpper(strings.TrimSpace(doc.TransferDataHash)),
			viewHash: viewHash,
		}, nil

	case "":
		return normalizedDoc{}, errInvalidDoc
	default:
		return normalizedDoc{}, errUnsupportedDoc
	}
}

func validateDataName(name string) (string, error) {
	if name == "" || len(name) > 255 || !utf8.ValidString(name) {
		return "", errInvalidDoc
	}
	if name == "." || name == ".." || path.Base(name) != name || strings.ContainsAny(name, "/\\\x00") {
		return "", errInvalidDoc
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return "", errInvalidDoc
		}
	}
	return name, nil
}

func verifyOptionalSHA256(data []byte, expectedUpperHex string) error {
	if expectedUpperHex == "" {
		return nil
	}
	// Only enforce SHA-256 when the hash looks like a 64-hex SHA-256 digest
	// (legacy v2 clients may send MD5 or empty hashes).
	if len(expectedUpperHex) != 64 {
		return nil
	}
	sum := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), expectedUpperHex) {
		return errHashMismatch
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
