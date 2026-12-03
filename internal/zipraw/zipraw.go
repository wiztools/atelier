// Package zipraw writes ZIP entries with complete local file headers: the
// sizes and checksum up front, no trailing data descriptor, no extra field.
// Go's archive/zip streaming writer (CreateHeader) always defers an entry's
// sizes to a data descriptor after the data, which the EPUB container format
// forbids for its mimetype entry and which some strict readers dislike
// elsewhere; the entries here are encoded first and handed to CreateRaw.
package zipraw

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"hash/crc32"
	"io"
	"time"
)

// Add writes one entry. Data that is deflated is compressed here, so the
// compressed size is known before the header is written; images should stay
// stored (they are already compressed). modified is the entry's timestamp —
// pass the same instant for a rebuild to come out byte-identical.
func Add(zw *zip.Writer, name string, data []byte, deflate bool, modified time.Time) error {
	payload := data
	method := uint16(zip.Store)
	if deflate {
		var buf bytes.Buffer
		writer, err := flate.NewWriter(&buf, flate.DefaultCompression)
		if err != nil {
			return err
		}
		if _, err := writer.Write(data); err != nil {
			return err
		}
		if err := writer.Close(); err != nil {
			return err
		}
		payload, method = buf.Bytes(), zip.Deflate
	}
	header := &zip.FileHeader{Name: name, Method: method, CRC32: crc32.ChecksumIEEE(data)}
	header.UncompressedSize, header.UncompressedSize64 = uint32(len(data)), uint64(len(data))
	header.CompressedSize, header.CompressedSize64 = uint32(len(payload)), uint64(len(payload))
	// DOS timestamps hold two seconds; truncating keeps a rebuild of the same
	// content byte-identical. The zero time stays zero — a zero timestamp
	// adds no extra field, which the EPUB mimetype header must not carry.
	if !modified.IsZero() {
		header.SetModTime(modified.UTC().Truncate(2 * time.Second))
	}
	out, err := zw.CreateRaw(header)
	if err != nil {
		return err
	}
	_, err = out.Write(payload)
	return err
}

// Bytes assembles the entries into a buffer.
func Bytes(entries []Entry, modified time.Time) ([]byte, error) {
	var buf bytes.Buffer
	if err := Write(&buf, entries, modified); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Entry is one file of an archive before encoding.
type Entry struct {
	Name    string
	Data    []byte
	Deflate bool
}

// Write writes the entries in order.
func Write(w io.Writer, entries []Entry, modified time.Time) error {
	zw := zip.NewWriter(w)
	for _, entry := range entries {
		if err := Add(zw, entry.Name, entry.Data, entry.Deflate, modified); err != nil {
			return err
		}
	}
	return zw.Close()
}
