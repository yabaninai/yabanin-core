package upstream

import (
	"errors"
	"net/http"
)

// NewPinnedPool keeps each credential on its verified endpoint, including
// when another destination is independently approved for a different key.
func NewPinnedPool(opts Options) *Pool {
	pool := NewPool(opts)
	pool.pinned = true
	return pool
}

func (p *Pool) newPoolClient(opts Options) (*Client, error) {
	c, err := NewClientWithAdapter(opts)
	if err != nil {
		return nil, err
	}
	if p.pinned {
		c.client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("verified chat redirect refused")
		}
	}
	return c, nil
}
