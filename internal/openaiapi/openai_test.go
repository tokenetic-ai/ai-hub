package openaiapi

import (
	"testing"
	"time"
)

func TestBlobCacheExpiresAndBounds(t *testing.T) {
	c := NewBlobCache(10, time.Hour)
	c.put("a", []byte("12345"), "x")
	c.put("b", []byte("12345"), "x")
	c.put("c", []byte("1"), "x")
	if _, ok := c.get("a"); ok {
		t.Error("over the size cap the oldest goes")
	}
	if _, ok := c.get("c"); !ok {
		t.Error("newest kept")
	}
	c = NewBlobCache(100, time.Millisecond)
	c.put("a", []byte("1"), "x")
	time.Sleep(5 * time.Millisecond)
	if _, ok := c.get("a"); ok {
		t.Error("expired item served")
	}
}
