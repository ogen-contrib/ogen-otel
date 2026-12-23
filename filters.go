package ogenotel

import (
	"net/http"
	"strings"
)

// Filter determines whether an HTTP request and its resolved [RouteInfo] should
// be instrumented. Returning true instruments the request; returning false
// skips span and metric recording while still serving the underlying handler.
type Filter func(r *http.Request, route RouteInfo) bool

// WithFilter registers a [Filter] predicate. Every registered filter must
// return true for a request to be instrumented. Passing nil is ignored.
func WithFilter(fn Filter) Option {
	return func(c *config) {
		if fn != nil {
			c.filters = append(c.filters, fn)
		}
	}
}

// Accept registers a [Filter] that instruments only requests matching fn.
func Accept(fn Filter) Option {
	return WithFilter(fn)
}

// Ignore registers a [Filter] that suppresses instrumentation for requests
// matching fn. Passing nil is ignored.
func Ignore(fn Filter) Option {
	if fn == nil {
		return nil
	}
	return WithFilter(func(r *http.Request, route RouteInfo) bool {
		return !fn(r, route)
	})
}

// AcceptOperationID instruments only requests matching one of the given OpenAPI
// operation IDs (or operation names when operationId is unset).
func AcceptOperationID(ids ...string) Option {
	set := makeSet(ids, false)
	return WithFilter(func(_ *http.Request, route RouteInfo) bool {
		return matchOperationID(set, route)
	})
}

// IgnoreOperationID skips instrumentation for requests matching any of the
// given OpenAPI operation IDs (or operation names when operationId is unset).
func IgnoreOperationID(ids ...string) Option {
	set := makeSet(ids, false)
	if len(set) == 0 {
		return nil
	}
	return WithFilter(func(_ *http.Request, route RouteInfo) bool {
		return !matchOperationID(set, route)
	})
}

// AcceptOperationGroup instruments only requests matching one of the given
// x-ogen-operation-group names.
func AcceptOperationGroup(groups ...string) Option {
	set := makeSet(groups, false)
	return WithFilter(func(_ *http.Request, route RouteInfo) bool {
		return matchOperationGroup(set, route)
	})
}

// IgnoreOperationGroup skips instrumentation for requests matching any of the
// given x-ogen-operation-group names.
func IgnoreOperationGroup(groups ...string) Option {
	set := makeSet(groups, false)
	if len(set) == 0 {
		return nil
	}
	return WithFilter(func(_ *http.Request, route RouteInfo) bool {
		return !matchOperationGroup(set, route)
	})
}

// AcceptPathPattern instruments only requests matching one of the given OpenAPI
// path patterns (for example, "/v1/items/{item_id}").
func AcceptPathPattern(patterns ...string) Option {
	set := makeSet(patterns, false)
	return WithFilter(func(r *http.Request, route RouteInfo) bool {
		return matchPathPattern(set, r, route)
	})
}

// IgnorePathPattern skips instrumentation for requests matching any of the
// given OpenAPI path patterns (for example, "/healthz").
func IgnorePathPattern(patterns ...string) Option {
	set := makeSet(patterns, false)
	if len(set) == 0 {
		return nil
	}
	return WithFilter(func(r *http.Request, route RouteInfo) bool {
		return !matchPathPattern(set, r, route)
	})
}

// AcceptMethod instruments only requests whose HTTP method matches one of the
// given methods (case-insensitive).
func AcceptMethod(methods ...string) Option {
	set := makeSet(methods, true)
	return WithFilter(func(r *http.Request, _ RouteInfo) bool {
		if r == nil {
			return false
		}
		_, ok := set[strings.ToUpper(r.Method)]
		return ok
	})
}

// IgnoreMethod skips instrumentation for requests whose HTTP method matches any
// of the given methods (case-insensitive).
func IgnoreMethod(methods ...string) Option {
	set := makeSet(methods, true)
	if len(set) == 0 {
		return nil
	}
	return WithFilter(func(r *http.Request, _ RouteInfo) bool {
		if r == nil {
			return true
		}
		_, ok := set[strings.ToUpper(r.Method)]
		return !ok
	})
}

func matchOperationID(set map[string]struct{}, route RouteInfo) bool {
	if !route.Matched || len(set) == 0 {
		return false
	}
	if _, ok := set[route.OperationID]; ok {
		return true
	}
	_, ok := set[route.effectiveID()]
	return ok
}

func matchOperationGroup(set map[string]struct{}, route RouteInfo) bool {
	if !route.Matched || route.OperationGroup == "" || len(set) == 0 {
		return false
	}
	_, ok := set[route.OperationGroup]
	return ok
}

func matchPathPattern(set map[string]struct{}, r *http.Request, route RouteInfo) bool {
	if len(set) == 0 {
		return false
	}
	if route.Matched && route.PathPattern != "" {
		_, ok := set[route.PathPattern]
		return ok
	}
	if !route.Matched && r != nil && r.Pattern != "" {
		if p := patternPath(r.Pattern); p != "" {
			_, ok := set[p]
			return ok
		}
	}
	return false
}

func patternPath(pattern string) string {
	if idx := strings.IndexByte(pattern, '/'); idx >= 0 {
		return pattern[idx:]
	}
	return ""
}

func makeSet(items []string, upper bool) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item == "" {
			continue
		}
		if upper {
			item = strings.ToUpper(item)
		}
		set[item] = struct{}{}
	}
	return set
}
