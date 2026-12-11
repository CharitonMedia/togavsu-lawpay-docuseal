package main

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
)

func TestServeReturnsBeforeShutdownDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		listenerClosed := make(chan struct{})
		handlerFinished := make(chan struct{})
		defer close(handlerFinished)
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
			if !errors.Is(err, http.ErrServerClosed) {
				t.Fatalf("stopping server: %v", err)
			}
		default:
			t.Fatal("server is waiting for shutdown to drain the handler")
		}
	})
}
