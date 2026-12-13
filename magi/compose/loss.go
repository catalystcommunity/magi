package compose

import (
	"strings"
	"time"
)

// The urgency of a notice of Magi about itself follows the risk: what is
// lost when nobody acts now? (docs/decisions/0025-system-feed.md)
//
//   - "page": the loss needs immediate attention. Example: a part that
//     watches a security feed stops, and security is lacking until a
//     person repairs it.
//   - "high": a capability is lost and Magi cannot repair it, but the
//     system runs, and the person can act later. Examples: speech-to-text
//     is lost; a decision role has no model and no repair; a part stays
//     unhealthy after the rules and the health model.
//   - A thing that happened and needs no action (a repair that worked, a
//     restart, a failover, a recovery, a role back on its host, a later
//     model of a route, an app update) is an entry in the system feed with
//     urgency "low" (happened). It is never "normal" or "high".
//
// A short loss does not need the person. The notice of a "high" loss goes
// only when the loss lasted repairWait, with a repair that Magi runs or
// with none: a loss that ends before is one low entry that tells the loss,
// its end, and the repair when there was one. The notice of a "page" loss
// goes at once.
//
// lossClasses is the one place that gives each thing that can raise a
// health notice its loss class: the urgency of its notice when it is lost
// and Magi cannot repair it. A key is a subject of an incident
// ("service/conversation") or the start of one ("service/"); the longest
// key that matches the subject wins. Today each part and each role of Magi
// is "high". Give "page" to a part whose loss needs immediate attention.
var lossClasses = map[string]string{
	"service/":   "high", // a service of Magi (the release watch, the call watch)
	"database/":  "high", // an instance of the database
	"queue/":     "high", // a queue of the workers of Magi
	"inference/": "high", // an inference host that left while it served roles
	"role/":      "high", // a model role (placement)
}

// repairWait is the time that a "high" loss must last before its notice
// goes. When Magi runs a repair (the loads of the placement controller, or
// the restart or rollback of the health model), the repair has this time.
// A variable for the tests.
var repairWait = 5 * time.Minute

// happened is the urgency of a notice about a thing that happened and
// needs no action.
const happened = "low"

// The titles of the low entry of a loss that ended before repairWait.
const (
	repairedTitle  = "Magi repaired a part of itself"
	shortLossTitle = "A part of Magi was lost for a short time"
)

// lossRank orders the loss classes.
var lossRank = map[string]int{"high": 1, "page": 2}

// lossClass returns the loss class of subject in classes: the class of the
// longest key that is the subject or a start of it. A subject with no key
// is "high": Magi cannot repair the loss of a thing that it does not know,
// and a page needs a declared class.
func lossClass(classes map[string]string, subject string) string {
	best, class := -1, "high"
	for k, c := range classes {
		if strings.HasPrefix(subject, k) && len(k) > best {
			best, class = len(k), c
		}
	}
	return class
}

// lossUrgency is the urgency of one notice about the loss of the subjects:
// the highest loss class of them in lossClasses.
func lossUrgency(subjects ...string) string {
	out := "high"
	for _, s := range subjects {
		if c := lossClass(lossClasses, s); lossRank[c] > lossRank[out] {
			out = c
		}
	}
	return out
}
