package contracts

import (
	"slices"
)

// Ports packages/chord/src/contracts/images.ts (tick images, D149: each version's ticks mapped to the ticks of a
// later version they became; composed on first use and kept with the history).

// TickImages maps each tick of one version to the ticks of a later one it became: itself (unchanged, changed),
// its new name, a split's targets, or none (removed).
type TickImages = map[string][]string

// imagesAt returns the images of the version at index of data's history at its current version; nil outside the
// history (an index it has no version at). Composed on first use from the nearest newer version already composed
// (the current version's ticks map to themselves), each version's kept for the history's life; a version whose step
// changed no tick (TickStep == nil) shares the next version's map.
func imagesAt(data *ContractData, index int) TickImages {
	if data == nil || index < 0 || index >= len(data.Versions) {
		return nil
	}
	if data.images == nil {
		data.images = &imagesCache{}
	}
	data.images.mu.Lock()
	defer data.images.mu.Unlock()
	if len(data.images.composed) != len(data.Versions) {
		data.images.composed = make([]TickImages, len(data.Versions))
	}
	if known := data.images.composed[index]; known != nil {
		return known
	}
	at := index + 1
	for at < len(data.Versions) && data.images.composed[at] == nil {
		at++
	}
	var images TickImages
	if at < len(data.Versions) {
		images = data.images.composed[at]
	} else {
		at = len(data.Versions) - 1
		images = sameTicks(data.Versions[at].Ticks)
		data.images.composed[at] = images
	}
	for at--; at >= index; at-- {
		if step := data.Versions[at+1].TickStep; step != nil {
			images = composeImages(step, images)
		}
		data.images.composed[at] = images
	}
	return images
}

// sameTicks maps each of ticks to itself: a version's images of its own ticks.
func sameTicks(ticks []TickData) TickImages {
	images := make(TickImages, len(ticks))
	for _, t := range ticks {
		images[t.Name] = []string{t.Name}
	}
	return images
}

// composeImages carries earlier (an older version's ticks mapped to the next version's) through later (the next
// version's ticks mapped to a later one's): the older version's ticks mapped to the later version's, as a new map.
func composeImages(earlier, later TickImages) TickImages {
	images := make(TickImages, len(earlier))
	for tick, next := range earlier {
		var mapped []string
		for _, name := range next {
			mapped = append(mapped, later[name]...)
		}
		if mapped == nil {
			mapped = []string{}
		}
		images[tick] = mapped
	}
	return images
}

// cloneTickImages deep-clones a TickImages map (nil stays nil).
func cloneTickImages(src TickImages) TickImages {
	if src == nil {
		return nil
	}
	out := make(TickImages, len(src))
	for k, v := range src {
		out[k] = slices.Clone(v)
	}
	return out
}

// cloneTickData deep-clones a slice of TickData.
func cloneTickData(src []TickData) []TickData {
	if len(src) == 0 {
		return nil
	}
	out := make([]TickData, len(src))
	for i, t := range src {
		out[i] = TickData{
			TickInfo: TickInfo{
				Name:  t.Name,
				Label: cloneMessageDataPtr(t.Label),
				Gives: slices.Clone(t.Gives),
			},
			Closure: slices.Clone(t.Closure),
			Members: slices.Clone(t.Members),
		}
	}
	return out
}

func cloneMessageDataPtr(m *MessageData) *MessageData {
	if m == nil {
		return nil
	}
	cp := *m
	if m.Params != nil {
		cp.Params = slices.Clone(m.Params)
	}
	return &cp
}
