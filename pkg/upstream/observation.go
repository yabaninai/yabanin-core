package upstream

import (
	"context"
	"io"
	"net/http"
)

// ExchangeObserver sees transport boundaries, never request or response contents.
type ExchangeObserver interface {
	Dispatch()
	Answer(status int)
	FirstBodyByte()
	TransportFailure(error)
}
type observerKey struct{}

// WithExchangeObserver attaches a bounded per-exchange observer to the context.
func WithExchangeObserver(ctx context.Context, o ExchangeObserver) context.Context {
	return context.WithValue(ctx, observerKey{}, o)
}

func observeExchange(req *http.Request, do func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	o, _ := req.Context().Value(observerKey{}).(ExchangeObserver)
	if o == nil {
		return do(req)
	}
	o.Dispatch()
	resp, err := do(req)
	if err != nil {
		o.TransportFailure(err)
		return resp, err
	}
	o.Answer(resp.StatusCode)
	resp.Body = &observedBody{ReadCloser: resp.Body, observer: o}
	return resp, nil
}

type observedBody struct {
	io.ReadCloser
	observer ExchangeObserver
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && b.observer != nil {
		b.observer.FirstBodyByte()
		b.observer = nil
	}
	return n, err
}
