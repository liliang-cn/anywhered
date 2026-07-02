package ringbuf

import (
	"bytes"
	"testing"
)

func TestRingUnderCapacity(t *testing.T) {
	r := New(8)
	r.Write([]byte("abc"))
	if got := r.Snapshot(); !bytes.Equal(got, []byte("abc")) {
		t.Fatalf("got %q want %q", got, "abc")
	}
}

func TestRingOverCapacityKeepsNewest(t *testing.T) {
	r := New(4)
	r.Write([]byte("abcdef"))
	if got := r.Snapshot(); !bytes.Equal(got, []byte("cdef")) {
		t.Fatalf("got %q want %q", got, "cdef")
	}
}

func TestRingMultipleWritesWrap(t *testing.T) {
	r := New(4)
	r.Write([]byte("ab"))
	r.Write([]byte("cd"))
	r.Write([]byte("ef"))
	if got := r.Snapshot(); !bytes.Equal(got, []byte("cdef")) {
		t.Fatalf("got %q want %q", got, "cdef")
	}
}
