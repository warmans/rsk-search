package gif

import "time"

const (
	// MaxDuration is the total time a generated gif may cover. Dialog past this
	// point is cut off, which keeps the file small enough to upload to discord.
	MaxDuration = 15 * time.Second

	// MinSegmentDuration is how long a line is shown at minimum. Lines that
	// are shorter, or have no duration at all (e.g. song markers), are held for
	// this long so that they can be read.
	MinSegmentDuration = time.Second

	// MaxTextLength is how much text, in bytes, the lines of a gif may hold
	// in total. A gif's text travels in the request made for it, and this
	// keeps that request short enough to be accepted.
	MaxTextLength = 2000
)

// Line is a single line of dialog and where it sits on the episode timeline.
type Line struct {
	Actor string
	Text  string
	Start time.Duration
	End   time.Duration
}

// Segment is the part of a gif that displays a single line. Each segment has
// its own source clip (selected by actor) and text overlay.
type Segment struct {
	Actor    string
	Text     string
	Duration time.Duration
}

// Plan splits lines into one gif segment per line. Segments are shortened, or
// dropped from the end, to fit within MaxDuration. truncated is true if any
// line was shortened or dropped.
func Plan(lines []Line) (segments []Segment, truncated bool) {
	segments = make([]Segment, 0, len(lines))
	remaining := MaxDuration
	for _, line := range lines {
		duration := max(line.End-line.Start, MinSegmentDuration)
		if duration > remaining {
			truncated = true
			// never show a line for less than the minimum duration
			if remaining < MinSegmentDuration {
				break
			}
			duration = remaining
		}
		segments = append(segments, Segment{
			Actor:    line.Actor,
			Text:     line.Text,
			Duration: duration,
		})
		remaining -= duration
	}
	return segments, truncated
}
