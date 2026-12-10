package gif

import (
	"testing"
	"time"
)

func TestPlan(t *testing.T) {
	sec := time.Second
	tests := []struct {
		name      string
		lines     []Line
		want      []Segment
		truncated bool
	}{
		{
			name:  "no lines",
			lines: []Line{},
			want:  []Segment{},
		},
		{
			name: "each line is shown for its own duration",
			lines: []Line{
				{Actor: "karl", Text: "one", Start: 0, End: 3 * sec},
				{Actor: "ricky", Text: "two", Start: 3 * sec, End: 10 * sec},
			},
			want: []Segment{
				{Actor: "karl", Text: "one", Duration: 3 * sec},
				{Actor: "ricky", Text: "two", Duration: 7 * sec},
			},
		},
		{
			name: "short lines are held for the minimum duration",
			lines: []Line{
				{Actor: "karl", Text: "what", Start: 0, End: 200 * time.Millisecond},
				{Actor: "ricky", Text: "nothing", Start: 200 * time.Millisecond, End: 400 * time.Millisecond},
			},
			want: []Segment{
				{Actor: "karl", Text: "what", Duration: sec},
				{Actor: "ricky", Text: "nothing", Duration: sec},
			},
		},
		{
			name: "lines without a duration are still shown",
			lines: []Line{
				{Actor: "", Text: "some song", Start: 5 * sec, End: 5 * sec},
				{Actor: "steve", Text: "after the song", Start: 5 * sec, End: 6 * sec},
			},
			want: []Segment{
				{Actor: "", Text: "some song", Duration: sec},
				{Actor: "steve", Text: "after the song", Duration: sec},
			},
		},
		{
			name: "a single long line is cut off at the maximum duration",
			lines: []Line{
				{Actor: "karl", Text: "rambling", Start: 0, End: 30 * sec},
			},
			want: []Segment{
				{Actor: "karl", Text: "rambling", Duration: 15 * sec},
			},
			truncated: true,
		},
		{
			name: "lines that exactly fill the maximum duration are not truncated",
			lines: []Line{
				{Actor: "karl", Text: "one", Start: 0, End: 10 * sec},
				{Actor: "ricky", Text: "two", Start: 10 * sec, End: 15 * sec},
			},
			want: []Segment{
				{Actor: "karl", Text: "one", Duration: 10 * sec},
				{Actor: "ricky", Text: "two", Duration: 5 * sec},
			},
		},
		{
			name: "the line that crosses the maximum is shortened and the rest are dropped",
			lines: []Line{
				{Actor: "karl", Text: "one", Start: 0, End: 10 * sec},
				{Actor: "ricky", Text: "two", Start: 10 * sec, End: 20 * sec},
				{Actor: "steve", Text: "three", Start: 20 * sec, End: 23 * sec},
			},
			want: []Segment{
				{Actor: "karl", Text: "one", Duration: 10 * sec},
				{Actor: "ricky", Text: "two", Duration: 5 * sec},
			},
			truncated: true,
		},
		{
			name: "a line that cannot be shown for the minimum duration is dropped",
			lines: []Line{
				{Actor: "karl", Text: "one", Start: 0, End: 14600 * time.Millisecond},
				{Actor: "ricky", Text: "two", Start: 14600 * time.Millisecond, End: 15600 * time.Millisecond},
			},
			want: []Segment{
				{Actor: "karl", Text: "one", Duration: 14600 * time.Millisecond},
			},
			truncated: true,
		},
		{
			name: "shortened lines still count towards the total",
			lines: []Line{
				{Actor: "karl", Text: "one", Start: 0, End: 500 * time.Millisecond},
				{Actor: "ricky", Text: "two", Start: 500 * time.Millisecond, End: 1 * sec},
				{Actor: "steve", Text: "three", Start: 1 * sec, End: 15 * sec},
			},
			want: []Segment{
				{Actor: "karl", Text: "one", Duration: sec},
				{Actor: "ricky", Text: "two", Duration: sec},
				{Actor: "steve", Text: "three", Duration: 13 * sec},
			},
			truncated: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, truncated := Plan(tt.lines)
			if truncated != tt.truncated {
				t.Errorf("Plan() truncated = %v, want %v", truncated, tt.truncated)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("Plan() returned %d segments (%+v), want %d", len(got), got, len(tt.want))
			}
			for i, want := range tt.want {
				if got[i] != want {
					t.Errorf("Plan() segment %d = %+v, want %+v", i, got[i], want)
				}
			}
		})
	}
}
