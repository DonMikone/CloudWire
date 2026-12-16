package nfs

import (
	"sync"
	"time"
)

// CloudWire patch (see docs/adr/0016): verifiers of EXCLUSIVE CREATEs, so a
// retransmitted create (same verifier) is answered as success instead of
// NFS3ERR_EXIST (RFC 1813 §3.3.8).
//
// ponytail: verifiers live in memory for exclusiveCreateTTL; a retransmission after a server restart or later than that gets NFS3ERR_EXIST. Upgrade path: persist the verifier in the file's atime/mtime as RFC 1813 suggests.
const exclusiveCreateTTL = 2 * time.Minute

type exclusiveEntry struct {
	verf [8]byte
	at   time.Time
}

var exclusiveCreates = struct {
	sync.Mutex
	m map[string]exclusiveEntry
}{m: map[string]exclusiveEntry{}}

func rememberExclusiveCreate(path string, verf [8]byte) {
	now := time.Now()
	exclusiveCreates.Lock()
	defer exclusiveCreates.Unlock()
	if len(exclusiveCreates.m) > 256 {
		for p, e := range exclusiveCreates.m {
			if now.Sub(e.at) > exclusiveCreateTTL {
				delete(exclusiveCreates.m, p)
			}
		}
	}
	exclusiveCreates.m[path] = exclusiveEntry{verf: verf, at: now}
}

func exclusiveRetransmit(path string, verf [8]byte) bool {
	exclusiveCreates.Lock()
	defer exclusiveCreates.Unlock()
	e, ok := exclusiveCreates.m[path]
	return ok && e.verf == verf && time.Since(e.at) <= exclusiveCreateTTL
}
