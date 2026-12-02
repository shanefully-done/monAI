package store

import (
	"time"
)

// NowUnix returns the current Unix second. Overridable in tests via WithNow.
func NowUnix() int64 { return time.Now().Unix() }

// now is the store's clock. It is a field on DB so an injected engine clock and
// the database agree on "now"; the package-level default keeps older call sites
// honest.
var NowFunc = func() time.Time { return time.Now().UTC() }

func nowUnix() int64 { return NowFunc().Unix() }
