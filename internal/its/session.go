package its

import "net/http"

// client bundles an HTTP client with its guard and the secrets seen on the session.
type client struct {
	http    *http.Client
	guard   *Guard
	secrets []string
}

func newSession(g *Guard, tr *http.Transport) *client {
	return &client{http: newClient(g, tr), guard: g}
}

// secret remembers values that must be scrubbed from anything saved or shown.
func (c *client) secret(values ...string) {
next:
	for _, v := range values {
		if len(v) < 4 {
			continue
		}
		for _, old := range c.secrets {
			if old == v {
				continue next
			}
		}
		c.secrets = append(c.secrets, v)
	}
}
