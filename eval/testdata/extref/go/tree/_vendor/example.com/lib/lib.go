package lib

// Parse reads a value.
func Parse(s string) int { return len(s) }

// Client sends requests.
type Client struct {
	Timeout int
}

// Do sends one request.
func (c *Client) Do(path string) error { return nil }

// Version is the library version.
const Version = "1.4.2"
