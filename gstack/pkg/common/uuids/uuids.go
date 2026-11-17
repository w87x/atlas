package uuids

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
)

// Hex32 returns a 32-char lowercase hex id without dashes, keystone-style.
func Hex32() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// UUID returns a canonical 36-char dashed UUID v4, nova/glance/cinder/neutron-style.
func UUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ReqID returns an Openstack-style request id: req-<32 hex>.
func ReqID() string { return "req-" + Hex32() }
