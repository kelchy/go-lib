package convex

import "context"

// Query executes a query function, for example "messages:list". ctx can be nil.
func (client *Client) Query(ctx context.Context, path string, args Args) (interface{}, error) {
	return client.call(ctx, "CONVEX_QUERY", "/api/query", "", path, args, true)
}

// QueryInto executes a query function and decodes the result into out, a
// pointer to a struct, slice or other JSON-shaped value. Use it over Query
// when the caller wants typed results. ctx can be nil.
func (client *Client) QueryInto(ctx context.Context, path string, args Args, out interface{}) error {
	value, err := client.Query(ctx, path, args)
	if err != nil {
		return err
	}
	if err := decodeInto(value, out); err != nil {
		client.log.Error("CONVEX_QUERY", err)
		return err
	}
	return nil
}
