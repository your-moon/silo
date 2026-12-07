package scan

import "time"

// ApplyHistory fills last-used from earlier snapshots: the last time an item
// was seen in use, a last-used carried over from before its container was
// removed, and as a floor the first time we saw it at all ("unused since at
// least then"). It never uses creation dates. Items with no evidence keep a
// zero LastUsed and are not proposed for cleanup.
func ApplyHistory(items []Item, history []*Snapshot, now time.Time) {
	type seen struct {
		first, inUse, last time.Time
	}
	byID := map[string]*seen{}
	for _, h := range history { // oldest first
		for _, it := range h.Items {
			s := byID[it.ID]
			if s == nil {
				s = &seen{first: h.Time}
				byID[it.ID] = s
			}
			if it.InUse && h.Time.After(s.inUse) {
				s.inUse = h.Time
			}
			if it.LastUsedSrc != "first-seen" && it.LastUsedSrc != "" && it.LastUsed.After(s.last) {
				s.last = it.LastUsed
			}
		}
	}
	for i := range items {
		it := &items[i]
		if it.Kind == KindDir {
			continue
		}
		if it.InUse && it.LastUsedSrc == "" {
			it.LastUsed, it.LastUsedSrc = now, "running"
		}
		s := byID[it.ID]
		if s == nil {
			continue
		}
		for _, t := range []time.Time{s.inUse, s.last} {
			if t.After(it.LastUsed) {
				it.LastUsed, it.LastUsedSrc = t, "history"
			}
		}
		if it.LastUsed.IsZero() {
			it.LastUsed, it.LastUsedSrc = s.first, "first-seen"
		}
	}
}

// InheritFromChildren makes an image at least as recently used as any image
// built on it (docuum's rule): removing a base would break its children.
func InheritFromChildren(items []Item) {
	idx := map[string]int{}
	for i, it := range items {
		if it.Kind == KindImage && it.ImageID != "" {
			idx[it.ImageID] = i
		}
	}
	for _, it := range items {
		if it.Kind != KindImage || it.LastUsed.IsZero() {
			continue
		}
		cur, hops := it.ParentID, 0
		for cur != "" && hops < 128 {
			j, ok := idx[cur]
			if !ok {
				break
			}
			if it.LastUsed.After(items[j].LastUsed) {
				items[j].LastUsed, items[j].LastUsedSrc = it.LastUsed, "history"
			}
			cur = items[j].ParentID
			hops++
		}
	}
}
