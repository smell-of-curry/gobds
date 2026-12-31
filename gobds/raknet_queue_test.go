package gobds

import (
	"testing"
	"time"

	"github.com/sandertv/go-raknet"
)

// One client whose packets nobody reads must not stop the listener for everyone else.
func TestRakNetFullQueueDropsOnlyItsConnection(t *testing.T) {
	// Both clients share one IP here, so a block after the error would hide the result.
	listener, err := raknet.ListenConfig{BlockDuration: -1}.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	flood, err := raknet.DialTimeout(listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = flood.Close() }()
	unread, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unread.Close() }()

	for range 6000 {
		if _, err := flood.Write([]byte{0xfe, 1, 2, 3}); err != nil {
			break
		}
	}
	other, err := raknet.DialTimeout(listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("the listener stopped answering: %v", err)
	}
	_ = other.Close()
}
