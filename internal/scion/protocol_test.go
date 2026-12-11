package scion

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestWorkerPeerAcknowledgesCheckpointBeforeContinuing(t *testing.T) {
	hostConn, workerConn := net.Pipe()
	defer hostConn.Close()
	defer workerConn.Close()
	entered := make(chan struct{})
	release := make(chan struct{})
	host := NewWorkerPeer(t.Context(), hostConn, JSONWorkerWriter(hostConn), func(ctx context.Context, frame WorkerFrame) (WorkerFrame, error) {
		if frame.Kind != "checkpoint" {
			return WorkerFrame{}, errors.New("unexpected request")
		}
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return WorkerFrame{}, ctx.Err()
		}
		return WorkerFrame{}, nil
	})
	defer host.Close()
	var worker *WorkerPeer
	worker = NewWorkerPeer(t.Context(), workerConn, JSONWorkerWriter(workerConn), func(ctx context.Context, frame WorkerFrame) (WorkerFrame, error) {
		if frame.Kind != "init" {
			return WorkerFrame{}, errors.New("unexpected request")
		}
		_, err := worker.Request(ctx, WorkerFrame{Kind: "checkpoint"})
		return WorkerFrame{}, err
	})
	defer worker.Close()
	done := make(chan error, 1)
	go func() { _, err := host.Request(t.Context(), WorkerFrame{Kind: "init"}); done <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("nested checkpoint request deadlocked")
	}
	select {
	case <-done:
		t.Fatal("worker continued before durable acknowledgement")
	default:
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("checkpoint acknowledgement was not delivered")
	}
}
func TestWorkerPeerEOFCancelsInflightWork(t *testing.T) {
	hostConn, workerConn := net.Pipe()
	entered := make(chan struct{})
	stopped := make(chan struct{})
	worker := NewWorkerPeer(t.Context(), workerConn, JSONWorkerWriter(workerConn), func(ctx context.Context, frame WorkerFrame) (WorkerFrame, error) {
		close(entered)
		<-ctx.Done()
		close(stopped)
		return WorkerFrame{}, ctx.Err()
	})
	defer worker.Close()
	defer workerConn.Close()
	encoder := JSONWorkerWriter(hostConn)
	if err := encoder(t.Context(), WorkerFrame{Kind: "ask", ID: 1}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("request did not start")
	}
	_ = hostConn.Close()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("EOF left in-flight work running")
	}
}
