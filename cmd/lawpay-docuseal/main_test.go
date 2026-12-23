package main

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
)

func TestServeWaitsForShutdownToDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		listenerClosed := make(chan struct{})
		handlerFinished := make(chan struct{})
		listen := func() error {
			<-listenerClosed
			return http.ErrServerClosed
		}
		shutdown := func(context.Context) error {
			close(listenerClosed)
			<-handlerFinished
			return nil
		}

		done := make(chan error, 1)
		go func() { done <- serveHTTP(ctx, listen, shutdown) }()
		stop()
		synctest.Wait()
		select {
		case err := <-done:
			close(handlerFinished)
			t.Fatalf("server returned before the handler finished: %v", err)
		default:
		}
		close(handlerFinished)
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("stopping server: %v", err)
		}
	})
}
