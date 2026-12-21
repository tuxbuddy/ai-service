package attachment

import (
	"bytes"
	"compress/flate"
	"testing"
)

func pdfStreamFixture(t *testing.T, payload []byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	zw, err := flate.NewWriter(&compressed, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	out.WriteString("stream\n")
	out.Write(compressed.Bytes())
	out.WriteString("\nendstream")
	return out.Bytes()
}

func TestPDFStreamBudgetLimitsTotalDecodedBytes(t *testing.T) {
	data := append(
		pdfStreamFixture(t, bytes.Repeat([]byte("A"), 1000)),
		pdfStreamFixture(t, bytes.Repeat([]byte("B"), 1000))...,
	)
	streams := pdfStreamsWithLimit(data, 1200)
	total := 0
	for _, s := range streams {
		total += len(s)
	}
	if len(streams) == 0 || total > 1200 {
		t.Fatalf("streams=%d total=%d, want bounded by 1200", len(streams), total)
	}
	full := pdfStreams(data)
	if len(full) != 2 {
		t.Fatalf("default pdfStreams = %d streams, want 2", len(full))
	}
}
