package watchpage

import (
	"crypto/sha1"
	"fmt"
)

// The sim lane: a simulated atlas still watches pages — observations come
// from these fixtures instead. The value derives from the watch's URL, so it
// is stable across checks: the first watch_check records the baseline and
// every check after that says unchanged, the way a quiet real page would.
// The poller does not run in the sim lane; the watch tools answer as usual.

func (s *Service) simObserve(w watch) observation {
	sum := sha1.Sum([]byte(w.URL))
	n := (int(sum[0])<<8 | int(sum[1])) % 9000
	v := fmt.Sprintf("simulated reading: %.1f", 10+float64(n)/100)
	return observation{value: v, hash: hashOf(v)}
}
