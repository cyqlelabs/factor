package guest

// Proven reports whether the direct path has been taken into use.
func (c *Client) Proven() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}
