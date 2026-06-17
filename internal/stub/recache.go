package stub

import (
	"regexp"
	"sync"
)

// Patterns from stubs are checked on every request; compiling them each time
// cost 2 ms per request with 1000 regex stubs (docs/performance.md). Compiled
// patterns are kept here. The verification API also brings ad-hoc patterns,
// so the cache is bounded: past maxCached it is emptied and refills.
const maxCached = 4096

var (
	reMu    sync.RWMutex
	reCache = map[string]*regexp.Regexp{}
)

// compile is regexp.Compile with a cache. A bad pattern is not cached (stubs
// are validated when loaded, so it is rare).
func compile(expr string) (*regexp.Regexp, error) {
	reMu.RLock()
	re, ok := reCache[expr]
	reMu.RUnlock()
	if ok {
		return re, nil
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}
	reMu.Lock()
	if len(reCache) >= maxCached {
		reCache = map[string]*regexp.Regexp{}
	}
	reCache[expr] = re
	reMu.Unlock()
	return re, nil
}
