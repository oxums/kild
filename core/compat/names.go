package compat

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
)

// Names SQS clients see. SQS allows letters, digits, - and _ (80 at most),
// with .fifo at the end of a FIFO queue's name.

// FIFOSuffix ends a FIFO queue's name: SDKs and Celery look for it.
const FIFOSuffix = ".fifo"

// QueueName is a queue's name for SQS clients.
func QueueName(name string, fifo bool) string {
	name = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, name)
	if fifo {
		return name[:min(len(name), 80-len(FIFOSuffix))] + FIFOSuffix
	}
	return name[:min(len(name), 80)]
}

// Account is the 12-digit number that stands where AWS puts the account id.
// Every queue has its own, so a URL still names its queue after a rename.
func Account(queueID string) string {
	h := sha256.Sum256([]byte("kild.compat.account/" + queueID))
	return fmt.Sprintf("%012d", binary.BigEndian.Uint64(h[:])%1_000_000_000_000)
}

// QueueURL is a queue's URL under an endpoint.
func QueueURL(endpoint string, r *Resource) string {
	return strings.TrimSuffix(endpoint, "/") + "/" + Account(r.ID) + "/" + QueueName(r.Name, r.Config.FIFO)
}

// QueueARN names a queue as AWS does; the region is whatever the client signed for.
func QueueARN(region string, r *Resource) string {
	return "arn:aws:sqs:" + region + ":" + Account(r.ID) + ":" + QueueName(r.Name, r.Config.FIFO)
}

// RedisURL is a store's connection string.
func RedisURL(host string, port int, tls bool, password string) string {
	u := url.URL{Scheme: "redis", User: url.UserPassword("default", password), Host: fmt.Sprintf("%s:%d", host, port), Path: "/0"}
	if tls {
		u.Scheme = "rediss"
	}
	return u.String()
}

// Supported is a command or action a front answers, for the settings page and the docs.
type Supported struct {
	Name    string `json:"name"`
	Group   string `json:"group"`
	Summary string `json:"summary"`
	Write   bool   `json:"write" doc:"Changes data: a read-only key may not run it."`
}
