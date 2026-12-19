package console

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

func (c *Console) Serve(parent context.Context, addr, cert, keyFile string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if (cert == "") != (keyFile == "") || cert == "" && !net.ParseIP(host).IsLoopback() {
		return errors.New("非回环地址必须同时提供 -cert 和 -key")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	return c.serve(parent, ln, cert, keyFile)
}

func (c *Console) serve(parent context.Context, ln net.Listener, cert, keyFile string) error {
	ctx, stop := context.WithCancel(parent)
	defer stop()
	srv := &http.Server{Handler: c.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384, BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan error, 6)
	go func() {
		var err error
		if cert == "" {
			err = srv.Serve(ln)
		} else {
			err = srv.ServeTLS(ln, cert, keyFile)
		}
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		done <- err
		stop()
	}()
	go func() { c.diagnosticWorker(ctx); done <- nil }()
	go func() { done <- c.timer(ctx); stop() }()
	go func() { done <- c.worker(ctx); stop() }()
	go func() { done <- c.copyWorker(ctx); stop() }()
	go func() { done <- c.notificationWorker(ctx); stop() }()
	<-ctx.Done()
	// Wait for handlers to release both catalog connections before closing the store.
	shutdown := srv.Shutdown(context.Background())
	return errors.Join(shutdown, <-done, <-done, <-done, <-done, <-done, <-done)
}
