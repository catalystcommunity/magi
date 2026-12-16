package tokens

import "time"

// SetKeepEvery replaces KeepEvery for the Keep of l.
func SetKeepEvery(l *Linkchain, d time.Duration) { l.every = d }
