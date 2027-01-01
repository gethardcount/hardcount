// Package timeline sorts the lines of an activity list by two rules:
//
//   - Sort by the time that the line shows, and compare it as a time.Time. As
//     text it has only seconds, so two lines of one second could be in the
//     wrong order.
//   - When two times are equal, put the cause before its effect. Closing a
//     period gives all its rows one time, and the order they were saved in
//     says nothing. The list must say what comes first, by a rank or by an ID
//     in the order of creation.
package timeline

import (
	"sort"
	"time"
)

// SortStable sorts events by at, the oldest first. at must return the time
// that the list shows, or the order would contradict the times. tieLess
// decides only between equal times. Events that are equal in both keep their
// order.
func SortStable[E any](events []E, at func(E) time.Time, tieLess func(a, b E) bool) {
	sort.SliceStable(events, func(i, j int) bool {
		ai, aj := at(events[i]), at(events[j])
		if !ai.Equal(aj) {
			return ai.Before(aj)
		}
		return tieLess(events[i], events[j])
	})
}
