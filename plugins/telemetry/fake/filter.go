package fake

import "github.com/lu2000luk/kild/core/telemetry/query"

// The Kild filter syntax lives in core/telemetry/query, shared with o/victoria.
type (
	filter      = query.Filter
	syntaxError = query.SyntaxError
)

func parseFilter(q string) (*filter, error) { return query.Parse(q) }
