package http

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/draw"
	stdgif "image/gif"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/warmans/rsk-search/pkg/gif"
	"github.com/warmans/rsk-search/pkg/mediacache"
	"github.com/warmans/rsk-search/pkg/models"
	"github.com/warmans/rsk-search/pkg/util"
	"github.com/warmans/rsk-search/service/config"
	"go.uber.org/zap"
)

func TestFormatGifText(t *testing.T) {
	type args struct {
		maxLineLength int
		lines         []string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "no words given",
			args: args{
				maxLineLength: 5,
				lines:         []string{},
			},
			want: "",
		},
		{
			name: "single line fits within max length",
			args: args{
				maxLineLength: 10,
				lines:         []string{"foo"},
			},
			want: "foo",
		},
		{
			name: "many lines where each fits within max length",
			args: args{
				maxLineLength: 10,
				lines:         []string{"foo", "bar", "baz"},
			},
			want: "foo\nbar\nbaz",
		},
		{
			name: "line does not fit within max length",
			args: args{
				maxLineLength: 7,
				lines:         []string{"foo", "bar bar bar", "baz baz"},
			},
			want: "foo\nbar bar\nbar\nbaz baz",
		},
		{
			name: "single word exceeds line length",
			args: args{
				maxLineLength: 10,
				lines:         []string{"foo baaaaaaaaaar", "baz baz"},
			},
			want: "foo\nbaaaaaaaaaar\nbaz baz",
		},
		{
			name: "single word exceeds line length",
			args: args{
				maxLineLength: 10,
				lines:         []string{"foo baaaaaaaaaar", "baz baz"},
			},
			want: "foo\nbaaaaaaaaaar\nbaz baz",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FormatGifText(tt.args.maxLineLength, tt.args.lines); got != tt.want {
				t.Errorf("FormatGifText() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDialogForGif(t *testing.T) {
	sec := time.Second
	episode := &models.Transcript{Transcript: []models.Dialog{
		{Position: 1, Content: "one", Timestamp: 0, Duration: sec},
		{Position: 2, Content: "song marker", Timestamp: sec, Duration: 0},
		{Position: 3, Content: "two", Timestamp: sec, Duration: sec},
	}}
	tests := []struct {
		name     string
		position string
		start    time.Duration
		end      time.Duration
		want     []string
		wantErr  bool
	}{
		{
			name:     "position range covering several lines",
			position: "1-3",
			want:     []string{"one", "song marker", "two"},
		},
		{
			name:     "position range excludes a line starting at the same moment as the first selected line",
			position: "3-3",
			want:     []string{"two"},
		},
		{
			name:     "position range of a single line that has no duration",
			position: "2-2",
			want:     []string{"song marker"},
		},
		{
			name:     "invalid position range",
			position: "three",
			wantErr:  true,
		},
		{
			name:  "timestamp range covering several lines",
			start: 0,
			end:   2 * sec,
			want:  []string{"one", "song marker", "two"},
		},
		{
			name:  "timestamp range starting partway through a line",
			start: 500 * time.Millisecond,
			end:   2 * sec,
			want:  []string{"song marker", "two"},
		},
		{
			name:  "timestamp range with no length matches nothing",
			start: sec,
			end:   sec,
			want:  nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dialog, err := dialogForGif(episode, tt.position, tt.start, tt.end)
			if (err != nil) != tt.wantErr {
				t.Fatalf("dialogForGif() error = %v, wantErr %v", err, tt.wantErr)
			}
			var got []string
			for _, d := range dialog {
				got = append(got, d.Content)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("dialogForGif() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGifArgs(t *testing.T) {
	drawText := func(text string) string {
		return fmt.Sprintf(
			"scale=596:336,setsar=1,drawtext=text='%s':expansion=none:fontcolor=white:fontsize=16:box=1:boxcolor=black@0.5:boxborderw=5:x=(w-text_w)/2:y=(h-(text_h+10))",
			text,
		)
	}
	tests := []struct {
		name     string
		segments []gif.Segment
		clips    map[string][]string
		want     []string
	}{
		{
			name: "a single segment is not concatenated",
			segments: []gif.Segment{
				{Actor: "karl", Text: "hello: there", Duration: 1580 * time.Millisecond},
			},
			clips: map[string][]string{"karl": {"karl-1.mp4"}},
			want: []string{
				"-hide_banner", "-loglevel", "error",
				"-stream_loop", "-1", "-ss", "N", "-t", "1.580", "-i", "/partials/karl-1.mp4",
				"-filter_complex", "[0:v]" + drawText(`hello\: there`) + "[v0]",
				"-map", "[v0]", "-f", "gif", "pipe:",
			},
		},
		{
			name: "each segment has its own input and text and is stitched to the others",
			segments: []gif.Segment{
				{Actor: "karl", Text: "hello: there", Duration: 1580 * time.Millisecond},
				{Actor: "ricky", Text: "it's me", Duration: 2 * time.Second},
				{Actor: "karl", Text: "again", Duration: time.Second},
			},
			clips: map[string][]string{"karl": {"karl-1.mp4"}, "ricky": {"ricky-1.mp4"}},
			want: []string{
				"-hide_banner", "-loglevel", "error",
				"-stream_loop", "-1", "-ss", "N", "-t", "1.580", "-i", "/partials/karl-1.mp4",
				"-stream_loop", "-1", "-ss", "N", "-t", "2.000", "-i", "/partials/ricky-1.mp4",
				"-stream_loop", "-1", "-ss", "N", "-t", "1.000", "-i", "/partials/karl-1.mp4",
				"-filter_complex",
				"[0:v]" + drawText(`hello\: there`) + "[v0];" +
					"[1:v]" + drawText(`it’s me`) + "[v1];" +
					"[2:v]" + drawText(`again`) + "[v2];" +
					"[v0][v1][v2]concat=n=3:v=1:a=0[out]",
				"-map", "[out]", "-f", "gif", "pipe:",
			},
		},
		{
			name: "actors without a clip use a still image which is looped to fill the duration",
			segments: []gif.Segment{
				{Actor: "claire", Text: "hello", Duration: 3 * time.Second},
				{Actor: "", Text: "some song", Duration: 4 * time.Second},
			},
			clips: map[string][]string{},
			want: []string{
				"-hide_banner", "-loglevel", "error",
				"-loop", "1", "-t", "3.000", "-i", "/partials/xfm.jpg",
				"-loop", "1", "-t", "4.000", "-i", "/partials/xfm.jpg",
				"-filter_complex",
				"[0:v]" + drawText(`hello`) + "[v0];" +
					"[1:v]" + drawText(`some song`) + "[v1];" +
					"[v0][v1]concat=n=2:v=1:a=0[out]",
				"-map", "[out]", "-f", "gif", "pipe:",
			},
		},
		{
			name: "a line whose text has been removed is drawn without any",
			segments: []gif.Segment{
				{Actor: "claire", Text: "", Duration: 3 * time.Second},
			},
			clips: map[string][]string{},
			want: []string{
				"-hide_banner", "-loglevel", "error",
				"-loop", "1", "-t", "3.000", "-i", "/partials/xfm.jpg",
				"-filter_complex", "[0:v]scale=596:336,setsar=1[v0]",
				"-map", "[v0]", "-f", "gif", "pipe:",
			},
		},
		{
			name: "text is drawn as it is given, with characters that mean something to ffmpeg escaped",
			segments: []gif.Segment{
				{Actor: "claire", Text: `it's 100% C:\karl`, Duration: 3 * time.Second},
			},
			clips: map[string][]string{},
			want: []string{
				"-hide_banner", "-loglevel", "error",
				"-loop", "1", "-t", "3.000", "-i", "/partials/xfm.jpg",
				"-filter_complex", "[0:v]" + drawText(`it’s 100% C\:\\karl`) + "[v0]",
				"-map", "[v0]", "-f", "gif", "pipe:",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &DownloadService{videoPartials: tt.clips}
			got := gifArgs(tt.segments, func(actor string) string {
				return path.Join("/partials", service.getVideoPartialName(actor))
			})

			// the seek offset is random so replace it with a placeholder before comparing
			for i, arg := range got {
				if arg != "-ss" {
					continue
				}
				ss, err := strconv.ParseFloat(got[i+1], 64)
				if err != nil || ss < 0 || ss >= gifClipSeekRange.Seconds() {
					t.Fatalf("unexpected seek offset %q", got[i+1])
				}
				got[i+1] = "N"
			}

			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("gifArgs() =\n%s\nwant\n%s", strings.Join(got, " "), strings.Join(tt.want, " "))
			}
		})
	}
}

type gifInput struct {
	clip string
	seek time.Duration
}

// gifInputs describes each input of the given ffmpeg arguments in order. A seek of -1 means
// the input has none e.g. a still image.
func gifInputs(args []string) []gifInput {
	inputs := []gifInput{}
	seek := time.Duration(-1)
	for i, arg := range args {
		switch arg {
		case "-ss":
			seek, _ = time.ParseDuration(args[i+1] + "s")
		case "-i":
			inputs = append(inputs, gifInput{clip: args[i+1], seek: seek})
			seek = -1
		}
	}
	return inputs
}

func TestGifArgsLinesByTheSameActorStartAtDifferentPointsOfTheSameClip(t *testing.T) {
	segments := []gif.Segment{
		{Actor: "karl", Text: "one", Duration: 2 * time.Second},
		{Actor: "ricky", Text: "two", Duration: time.Second},
		{Actor: "karl", Text: "three", Duration: 2 * time.Second},
		{Actor: "karl", Text: "four", Duration: 2 * time.Second},
		{Actor: "claire", Text: "five", Duration: time.Second},
	}
	// the start points are random so check several renders rather than rely on a lucky one
	for range 20 {
		// a different clip every time an actor is asked for one
		clips := map[string]int{}
		videoPartial := func(actor string) string {
			clips[actor]++
			return fmt.Sprintf("/partials/%s-%d.mp4", actor, clips[actor])
		}
		inputs := gifInputs(gifArgs(segments, videoPartial))
		for i, input := range inputs {
			if input.seek < -1 || input.seek >= gifClipSeekRange {
				t.Fatalf("line %d starts at %s into its clip, want a point within %s of its start", i, input.seek, gifClipSeekRange)
			}
		}

		// karl speaks lines 0, 2 and 3 and must keep the clip chosen for their first line
		if inputs[0].clip != "/partials/karl-1.mp4" {
			t.Errorf("karl's first line uses clip %q, want the first one offered", inputs[0].clip)
		}
		for _, line := range []int{2, 3} {
			if inputs[line].clip != inputs[0].clip {
				t.Errorf("karl's line %d uses clip %q, want %q as used for their other lines", line, inputs[line].clip, inputs[0].clip)
			}
		}

		// but each of them starts somewhere else in it
		for _, lines := range [][2]int{{0, 2}, {2, 3}} {
			if gap := inputs[lines[1]].seek - inputs[lines[0]].seek; gap < gifSeekGap && -gap < gifSeekGap {
				t.Errorf("karl's lines %d and %d start %s apart, want at least %s", lines[0], lines[1], gap, gifSeekGap)
			}
		}
	}
}

// markerPixelsPerClipFrame is how far the marker moves in the output of
// TestGifArgsLinesStartAtTheChosenPointOfTheClip for each frame of the source clip.
const markerPixelsPerClipFrame = float64(8*596) / 1072

// markerClipFrame returns which frame of the source clip a frame of
// TestGifArgsLinesStartAtTheChosenPointOfTheClip shows, judged by where its marker is.
func markerClipFrame(canvas *image.RGBA) int {
	for x := 0; x < canvas.Bounds().Dx(); x++ {
		r, g, b, _ := canvas.At(x, 22).RGBA()
		if r > 0xc000 && g > 0xc000 && b > 0xc000 {
			return int(math.Round(float64(x) / markerPixelsPerClipFrame))
		}
	}
	return -1
}

func TestGifArgsLinesStartAtTheChosenPointOfTheClip(t *testing.T) {
	requiresFfmpeg(t)

	// a clip with a marker that moves along the top by a known amount each frame, and a blue
	// still image for everyone else
	partials := t.TempDir()
	runFfmpeg(t,
		"-f", "lavfi", "-i", "color=black:s=1072x720:r=25:d=5.64",
		"-f", "lavfi", "-i", "color=white:s=32x32:r=25:d=5.64",
		"-filter_complex", "[0:v][1:v]overlay=x='n*8':y=32:shortest=1",
		"-c:v", "mpeg4", "-q:v", "3", "-pix_fmt", "yuv420p", filepath.Join(partials, "karl-1.mp4"),
	)
	runFfmpeg(t, "-f", "lavfi", "-i", "color=c=blue:s=320x240", "-frames:v", "1", filepath.Join(partials, "xfm.jpg"))

	args := gifArgs([]gif.Segment{
		{Actor: "karl", Text: "how long is a piece of string", Duration: 2 * time.Second},
		{Actor: "claire", Text: "far too long", Duration: time.Second},
		{Actor: "karl", Text: "I don't know", Duration: 2 * time.Second},
	}, func(actor string) string {
		if actor == "karl" {
			return filepath.Join(partials, "karl-1.mp4")
		}
		return filepath.Join(partials, "xfm.jpg")
	})

	cmd := exec.Command("ffmpeg", args...)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg failed: %v: %s", err, stderr.String())
	}
	decoded, err := stdgif.DecodeAll(&out)
	if err != nil {
		t.Fatalf("failed to decode gif: %v", err)
	}

	// the clip is black in the corner and the still image is blue, so karl's lines are the
	// frames where the corner turns black again. Record where each of them starts.
	starts := []int{}
	canvas := image.NewRGBA(image.Rect(0, 0, decoded.Config.Width, decoded.Config.Height))
	inClip := false
	for _, frame := range decoded.Image {
		draw.Draw(canvas, frame.Bounds(), frame, frame.Bounds().Min, draw.Src)
		_, _, blue, _ := canvas.At(10, 10).RGBA()
		nowInClip := blue < 0x4000
		if nowInClip && !inClip {
			starts = append(starts, markerClipFrame(canvas))
		}
		inClip = nowInClip
	}
	if len(starts) != 2 {
		t.Fatalf("found %d lines from the clip, want 2", len(starts))
	}

	// ffmpeg starts at the first frame at or after the chosen point. The first frame of a line
	// can differ by one depending on where the line before it ends.
	inputs := gifInputs(args)
	for i, line := range []int{0, 2} {
		want := int(math.Ceil(inputs[line].seek.Seconds() * 25))
		if starts[i] < want-2 || starts[i] > want+2 {
			t.Errorf("karl's line %d starts at frame %d of the clip, want %d", line, starts[i], want)
		}
	}
}

// requiresFfmpeg returns without doing anything unless an ffmpeg that is able
// to render gifs (it needs the drawtext filter) is installed.
func requiresFfmpeg(t *testing.T) {
	t.Helper()
	_, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	filters, err := exec.Command("ffmpeg", "-hide_banner", "-filters").Output()
	if err != nil || !strings.Contains(string(filters), "drawtext") {
		t.Skip("installed ffmpeg does not have the drawtext filter")
	}
}

func runFfmpeg(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", append([]string{"-hide_banner", "-loglevel", "error"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func TestServePartialAudioFileGif(t *testing.T) {
	requiresFfmpeg(t)

	// a red clip for karl and a blue still image for everyone else
	partials := t.TempDir()
	runFfmpeg(t, "-f", "lavfi", "-i", "color=c=red:s=1072x720:r=25:d=1", "-c:v", "mpeg4", "-pix_fmt", "yuv420p", filepath.Join(partials, "karl-1.mp4"))
	runFfmpeg(t, "-f", "lavfi", "-i", "color=c=blue:s=320x240", "-frames:v", "1", filepath.Join(partials, "xfm.jpg"))

	service := &DownloadService{
		logger:        zap.NewNop(),
		serviceConfig: config.SearchServiceConfig{VideoPartialsBasePath: partials},
		videoPartials: map[string][]string{"karl": {"karl-1.mp4"}},
	}
	// the song marker starts at the same moment as the first selected line, and must not be
	// included just because of that
	episode := &models.Transcript{Transcript: []models.Dialog{
		{Position: 1, Content: "song marker", Timestamp: 0, Duration: 0},
		{Position: 2, Actor: "karl", Content: "how long is a piece of string", Timestamp: 0, Duration: 1580 * time.Millisecond},
		{Position: 3, Actor: "claire", Content: "far too long", Timestamp: 1580 * time.Millisecond, Duration: 2 * time.Second},
		{Position: 4, Actor: "karl", Content: "I don't know", Timestamp: 3580 * time.Millisecond, Duration: time.Second},
		{Position: 5, Actor: "ricky", Content: "the line after the selection", Timestamp: 4580 * time.Millisecond, Duration: 2 * time.Second},
	}}

	resp := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/dl/media/xfm-S1E01.gif?pos=2-4", nil)
	err := service.servePartialAudioFile(req, resp, episode, "", 0, 6580*time.Millisecond, withOutputFormat("gif"))
	if err != nil {
		t.Fatalf("failed to serve gif: %v", err)
	}

	decoded, err := stdgif.DecodeAll(bytes.NewReader(resp.Body.Bytes()))
	if err != nil {
		t.Fatalf("failed to decode gif: %v", err)
	}

	// each line is shown for its own duration at 25fps. The frame count can
	// differ by one per segment depending on where the random seek lands.
	frameDuration := 0
	for _, delay := range decoded.Delay {
		frameDuration += delay * 10
	}
	if want, maxExtra := 4580, 3*40; frameDuration < want || frameDuration > want+maxExtra {
		t.Errorf("gif is %dms long, want between %dms and %dms", frameDuration, want, want+maxExtra)
	}

	// the clip for the actor speaking each line should be visible for that line e.g. red for
	// karl (1.58s = 40 frames) then blue for claire (2s = 50 frames) then red for karl again.
	// A segment boundary can move by a frame or two depending on where the random seek lands.
	canvas := image.NewRGBA(image.Rect(0, 0, decoded.Config.Width, decoded.Config.Height))
	tolerance := 10
	for i, frame := range decoded.Image {
		draw.Draw(canvas, frame.Bounds(), frame, frame.Bounds().Min, draw.Src)

		var wantRed bool
		switch {
		case i < 40-tolerance, i >= 90+tolerance:
			wantRed = true
		case i >= 40+tolerance && i < 90-tolerance:
			wantRed = false
		default:
			continue
		}
		r, g, b, _ := canvas.At(10, 10).RGBA()
		red := r > 0xc000 && g < 0x4000 && b < 0x4000
		if red != wantRed {
			t.Errorf("frame %d has colour rgba(%d,%d,%d), want red=%v", i, r>>8, g>>8, b>>8, wantRed)
		}
	}
}

func TestDialogWithText(t *testing.T) {
	dialog := []models.Dialog{
		{Position: 1, Actor: "karl", Content: "one"},
		{Position: 2, Actor: "ricky", Content: "two"},
	}
	tests := []struct {
		name    string
		text    []string
		want    []string
		wantErr bool
	}{
		{
			name: "no text leaves the dialog as it is",
			want: []string{"one", "two"},
		},
		{
			name: "each line takes the text given for it, even when that is empty",
			text: []string{"uno", ""},
			want: []string{"uno", ""},
		},
		{
			name:    "text for too few lines is an error",
			text:    []string{"uno"},
			wantErr: true,
		},
		{
			name:    "text for too many lines is an error",
			text:    []string{"uno", "dos", "tres"},
			wantErr: true,
		},
		{
			name:    "more text than a gif may hold is an error",
			text:    []string{strings.Repeat("a", gif.MaxTextLength), "two"},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := dialogWithText(dialog, tt.text)
			if (err != nil) != tt.wantErr {
				t.Fatalf("dialogWithText() error = %v, wantErr %v", err, tt.wantErr)
			}
			var content []string
			for _, d := range got {
				content = append(content, d.Content)
			}
			if !slices.Equal(content, tt.want) {
				t.Errorf("dialogWithText() = %v, want %v", content, tt.want)
			}
		})
	}
}

func TestServePartialAudioFileGifUsesTheTextGivenForEachLine(t *testing.T) {
	requiresFfmpeg(t)

	// unknown speakers get a still image, which makes a render the same every time
	partials := t.TempDir()
	runFfmpeg(t, "-f", "lavfi", "-i", "color=c=blue:s=320x240", "-frames:v", "1", filepath.Join(partials, "xfm.jpg"))
	service := &DownloadService{
		logger:        zap.NewNop(),
		serviceConfig: config.SearchServiceConfig{VideoPartialsBasePath: partials},
		videoPartials: map[string][]string{},
	}
	episode := &models.Transcript{Transcript: []models.Dialog{
		{Position: 1, Actor: "claire", Content: "how long is a piece of string", Timestamp: 0, Duration: time.Second},
		{Position: 2, Actor: "claire", Content: "far too long", Timestamp: time.Second, Duration: time.Second},
	}}
	render := func(episode *models.Transcript, query string) (*httptest.ResponseRecorder, error) {
		resp := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/dl/media/xfm-S1E01.gif?"+query, nil)
		err := service.servePartialAudioFile(req, resp, episode, "", 0, 2*time.Second, withOutputFormat("gif"))
		return resp, err
	}

	transcriptText, err := render(episode, "pos=1-2")
	if err != nil {
		t.Fatalf("failed to serve gif: %v", err)
	}
	edited, err := render(episode, "pos=1-2&text=how+short+is+a+piece+of+string&text=far+too+long")
	if err != nil {
		t.Fatalf("failed to serve gif with text: %v", err)
	}
	if bytes.Equal(edited.Body.Bytes(), transcriptText.Body.Bytes()) {
		t.Errorf("the text given for the lines did not change the gif")
	}

	// the result must be the gif the transcript would give if it held the edited text
	withEditedText := &models.Transcript{Transcript: slices.Clone(episode.Transcript)}
	withEditedText.Transcript[0].Content = "how short is a piece of string"
	expected, err := render(withEditedText, "pos=1-2")
	if err != nil {
		t.Fatalf("failed to serve gif: %v", err)
	}
	if !bytes.Equal(edited.Body.Bytes(), expected.Body.Bytes()) {
		t.Errorf("the gif did not show the text given for the lines the way it shows the transcript's own")
	}

	// text has to be given for every line
	resp, err := render(episode, "pos=1-2&text=only+one+line")
	if err == nil || resp.Code != http.StatusBadRequest {
		t.Errorf("text for only some of the lines gave status %d and error %v, want 400 and an error", resp.Code, err)
	}
}

func TestDownloadGifUsesTheTextGivenForEachLine(t *testing.T) {
	requiresFfmpeg(t)

	media := t.TempDir()
	if err := os.MkdirAll(filepath.Join(media, "video"), 0o700); err != nil {
		t.Fatal(err)
	}
	runFfmpeg(t, "-f", "lavfi", "-i", "color=c=red:s=320x240:r=25:d=2", "-pix_fmt", "yuv420p", filepath.Join(media, "video", "ep.mp4"))
	// the cache only stores anything if its directory exists
	cacheDir := filepath.Join(media, "cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cache, err := mediacache.NewCache(mediacache.Config{DataPath: cacheDir}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	service := &DownloadService{
		logger:        zap.NewNop(),
		serviceConfig: config.SearchServiceConfig{MediaBasePath: media},
		mediaCache:    cache,
	}
	episode := &models.Transcript{
		Publication: "xfm",
		Series:      1,
		Episode:     1,
		Media:       models.Media{VideoFileName: "ep.mp4"},
		Transcript: []models.Dialog{
			{Position: 1, Actor: "karl", Content: "one", Timestamp: 0, Duration: 2 * time.Second},
			{Position: 2, Actor: "ricky", Content: "two", Timestamp: time.Second, Duration: time.Second},
		},
	}
	render := func(text []string) *httptest.ResponseRecorder {
		resp := httptest.NewRecorder()
		service.downloadGif(context.Background(), resp, episode, 0, 2*time.Second, nil, text)
		return resp
	}

	transcriptText, again := render(nil), render(nil)
	if !bytes.Equal(transcriptText.Body.Bytes(), again.Body.Bytes()) {
		t.Fatal("two gifs of the transcript's own text differed, so the cache cannot be checked")
	}
	// without this the cache would not be in use and the checks on it would prove nothing
	if entries, err := os.ReadDir(cacheDir); err != nil || len(entries) != 1 {
		t.Fatalf("expected one gif to be cached, got %v and %v", entries, err)
	}

	edited := render([]string{"uno", "dos"})
	if bytes.Equal(edited.Body.Bytes(), transcriptText.Body.Bytes()) {
		t.Errorf("the text given for the lines did not change the gif")
	}
	// a gif with changed text is for one request only, so it must not be what a later request
	// for the transcript's own text gets back
	if after := render(nil); !bytes.Equal(after.Body.Bytes(), transcriptText.Body.Bytes()) {
		t.Errorf("a request without changed text was answered with a gif of changed text")
	}

	// a % sequence is drawn as it is written rather than replaced by what ffmpeg would read in it
	if sequence, digit := render([]string{"%{eif:1+1:d}", "two"}), render([]string{"2", "two"}); bytes.Equal(sequence.Body.Bytes(), digit.Body.Bytes()) {
		t.Errorf("the text %q was drawn as the 2 it would expand to", "%{eif:1+1:d}")
	}

	// text has to be given for every line
	if resp := render([]string{"uno"}); resp.Code != http.StatusBadRequest {
		t.Errorf("text for only some of the lines gave status %d, want 400", resp.Code)
	}
}

func TestGifTextIsDrawnAsItIsGiven(t *testing.T) {
	requiresFfmpeg(t)

	partials := t.TempDir()
	still := filepath.Join(partials, "xfm.jpg")
	runFfmpeg(t, "-f", "lavfi", "-i", "color=c=blue:s=320x240", "-frames:v", "1", still)
	textFile := filepath.Join(t.TempDir(), "text.txt")

	for _, text := range []string{
		"plain text",
		`it's 100% C:\karl`,
		`%{eif:1+1:d} frames`,
		"a,b;c[d]e",
		`say "hi" <b> & more`,
		"emoji 🎉 and ünïcödé",
		"two\nlines: here",
		`\`,
	} {
		t.Run(text, func(t *testing.T) {
			args := gifArgs([]gif.Segment{{Actor: "claire", Text: text, Duration: time.Second}}, func(string) string { return still })
			drawn := frameHashes(t, args)

			// the reference is the same frame with the text read from a file, which needs no
			// escaping, and with the reading of % sequences switched off. It is made from the
			// drawn frame's own arguments so that only where the text comes from differs.
			formatted := FormatGifText(56, reSplitDialog([]string{text}))
			if err := os.WriteFile(textFile, []byte(formatted), 0o600); err != nil {
				t.Fatal(err)
			}
			for k, arg := range args {
				if arg != "-filter_complex" {
					continue
				}
				withoutExpansion := strings.Replace(args[k+1], ":expansion=none", "", 1)
				args[k+1] = strings.Replace(withoutExpansion, "text='"+util.FfmpegSanitizeDrawtext(formatted)+"'", "textfile="+textFile+":expansion=none", 1)
			}
			if !strings.Contains(args[len(args)-6], "textfile=") {
				t.Fatalf("could not find the text in the arguments:\n%s", strings.Join(args, " "))
			}
			if expected := frameHashes(t, args); !slices.Equal(drawn, expected) {
				t.Errorf("%q was not drawn as it is given:\ngot  %v\nwant %v", text, drawn, expected)
			}
		})
	}
}

// frameHashes runs ffmpeg arguments that describe a single output and returns the hash of
// every frame of that output.
func frameHashes(t *testing.T, args []string) []string {
	t.Helper()

	cmd := exec.Command("ffmpeg", append(slices.Clone(args[:len(args)-3]), "-f", "framemd5", "-")...)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg failed: %v: %s", err, stderr.String())
	}
	hashes := []string{}
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, ", ")
		hashes = append(hashes, fields[len(fields)-1])
	}
	return hashes
}
