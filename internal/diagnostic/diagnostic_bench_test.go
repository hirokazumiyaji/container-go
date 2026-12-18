package diagnostic

import (
	"fmt"
	"io"
	"strings"
	"testing"
)

func BenchmarkRedactorTextNoSecret(b *testing.B) {
	r := NewHashedContextRedactor("session-token-value")
	line := "level=info msg=\"request handled\" method=GET path=/v1/items/42 status=200 duration=12ms"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := r.Text(line); got == "" {
			b.Fatal("empty text")
		}
	}
}

func BenchmarkRedactorTextPlain(b *testing.B) {
	r := NewHashedContextRedactor("session-token-value")
	line := "dial tcp 127.0.0.1:2375: connect: connection refused"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := r.Text(line); got == "" {
			b.Fatal("empty text")
		}
	}
}

func BenchmarkSanitizeClean(b *testing.B) {
	line := "level=info msg=\"request handled\" method=GET path=/v1/items/42 status=200"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := Sanitize(line); got == "" {
			b.Fatal("empty text")
		}
	}
}

func longLineInput(size int) string {
	return strings.Repeat("A", size) + "LATEST_FATAL_MARKER"
}

func normalLogInput(size int) string {
	const line = "level=info msg=\"request handled\" method=GET path=/v1/items/42 status=200 duration=12ms\n"
	var b strings.Builder
	b.Grow(size + len(line))
	for b.Len() < size {
		b.WriteString(line)
	}
	return b.String()
}

var longLineBenchSizes = []int{512 << 10, 1 << 20, 1536 << 10, 2 << 20}

func BenchmarkRedactTailLongLine(b *testing.B) {
	for _, size := range longLineBenchSizes {
		input := longLineInput(size)
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			r := NewRedactor()
			b.SetBytes(int64(len(input)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if tail, err := r.RedactTail(strings.NewReader(input), 1<<20); err != nil {
					b.Fatal(err)
				} else if tail == "" {
					b.Fatal("empty tail")
				}
			}
		})
	}
}

func BenchmarkRedactTailNormalLogs2MiB(b *testing.B) {
	input := normalLogInput(2 << 20)
	r := NewRedactor()
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if tail, err := r.RedactTail(strings.NewReader(input), 1<<20); err != nil {
			b.Fatal(err)
		} else if tail == "" {
			b.Fatal("empty tail")
		}
	}
}

func BenchmarkRedactReaderLongLine(b *testing.B) {
	for _, size := range longLineBenchSizes {
		input := longLineInput(size)
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			r := NewRedactor()
			b.SetBytes(int64(len(input)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := r.RedactReader(io.Discard, strings.NewReader(input)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkRedactReaderNormalLogs2MiB(b *testing.B) {
	input := normalLogInput(2 << 20)
	r := NewRedactor()
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := r.RedactReader(io.Discard, strings.NewReader(input)); err != nil {
			b.Fatal(err)
		}
	}
}
