package server

import (
	"github.com/StrafeChat/nebula/internal/config"
	"github.com/StrafeChat/nebula/internal/storage"
	"net"
	"strconv"
	"testing"
	"time"
)

func TestListenReportsBindFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	store, err := storage.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(&config.Config{Port: strconv.Itoa(listener.Addr().(*net.TCPAddr).Port), BodyLimitBytes: 1024}, store)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- server.ListenAndShutdown() }()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("bind failure returned success")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bind failure left the process waiting for a signal")
	}
}
