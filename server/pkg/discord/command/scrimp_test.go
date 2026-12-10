package command

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/warmans/rsk-search/gen/api"
	"github.com/warmans/rsk-search/pkg/discord"
	"github.com/warmans/rsk-search/pkg/discord/common"
	"github.com/warmans/rsk-search/pkg/gif"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestGifSelectionFits(t *testing.T) {
	sec := time.Second
	shortLines := func(count int) []gif.Line {
		lines := make([]gif.Line, 0, count)
		for i := 0; i < count; i++ {
			lines = append(lines, gif.Line{Start: time.Duration(i) * time.Millisecond, End: time.Duration(i+1) * time.Millisecond})
		}
		return lines
	}
	tests := []struct {
		name  string
		lines []gif.Line
		want  bool
	}{
		{
			name:  "a single line is never too long",
			lines: []gif.Line{{Actor: "karl", Start: 0, End: time.Hour}},
			want:  true,
		},
		{
			name: "lines that fit",
			lines: []gif.Line{
				{Actor: "karl", Start: 0, End: 3 * sec},
				{Actor: "ricky", Start: 3 * sec, End: 12 * sec},
			},
			want: true,
		},
		{
			name: "a line that would have to be cut short",
			lines: []gif.Line{
				{Actor: "karl", Start: 0, End: 10 * sec},
				{Actor: "ricky", Start: 10 * sec, End: 20 * sec},
			},
			want: false,
		},
		{
			name: "a line that would be dropped",
			lines: []gif.Line{
				{Actor: "karl", Start: 0, End: 15 * sec},
				{Actor: "ricky", Start: 15 * sec, End: 16 * sec},
			},
			want: false,
		},
		{
			name:  "short lines add up because each is shown for a minimum time",
			lines: shortLines(16),
			want:  false,
		},
		{
			name:  "short lines that still fit",
			lines: shortLines(15),
			want:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := gifSelectionFits(tt.lines); got != tt.want {
				t.Errorf("gifSelectionFits() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestButtonsOfferGifModeForMultipleLines(t *testing.T) {
	tests := []struct {
		name  string
		state ScrimpState
		want  []string
	}{
		{
			name:  "gif mode is offered when several lines are selected",
			state: ScrimpState{StartLine: 5, EndLine: 8, ContentModifier: ContentModifierTextOnly},
			want: []string{
				"Shift Dialog Backwards", "Shift Dialog Forward", "Add Previous Line", "Add Next Line",
				"Trim First Line", "Trim Last Line",
				"Post", "Audio & Text", "Audio Only", "GIF mode",
			},
		},
		{
			name:  "lines can be added and removed in gif mode",
			state: ScrimpState{StartLine: 5, EndLine: 8, ContentModifier: ContentModifierGifOnly},
			want: []string{
				"Shift Dialog Backwards", "Shift Dialog Forward", "Add Previous Line", "Add Next Line",
				"Trim First Line", "Trim Last Line",
				"Post", "Normal mode", "Randomize image", "Edit Text",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, row := range (&SearchCommand{}).buttons(tt.state, 100) {
				for _, button := range row.(discordgo.ActionsRow).Components {
					got = append(got, button.(discordgo.Button).Label)
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("buttons() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEditTextButtonIsMarkedOnceTextHasBeenEdited(t *testing.T) {
	tests := []struct {
		name  string
		state ScrimpState
		want  discordgo.ButtonStyle
	}{
		{
			name:  "not marked while no line is edited",
			state: ScrimpState{StartLine: 5, EndLine: 8, ContentModifier: ContentModifierGifOnly},
			want:  discordgo.SecondaryButton,
		},
		{
			name:  "marked once a selected line is edited",
			state: ScrimpState{StartLine: 5, EndLine: 8, ContentModifier: ContentModifierGifOnly, DialogOverride: map[int32]string{6: "changed"}},
			want:  discordgo.SuccessButton,
		},
		{
			name:  "not marked while only lines outside the selection are edited",
			state: ScrimpState{StartLine: 5, EndLine: 8, ContentModifier: ContentModifierGifOnly, DialogOverride: map[int32]string{9: "changed"}},
			want:  discordgo.SecondaryButton,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got *discordgo.ButtonStyle
			for _, row := range (&SearchCommand{}).buttons(tt.state, 100) {
				for _, component := range row.(discordgo.ActionsRow).Components {
					if button := component.(discordgo.Button); button.Label == "Edit Text" {
						style := button.Style
						got = &style
					}
				}
			}
			if got == nil || *got != tt.want {
				t.Errorf("the Edit Text button style is %v, want %v", got, tt.want)
			}
		})
	}
}

var gifTestDialog = []*api.Dialog{
	{Pos: 1, OffsetMs: 0, DurationMs: 3000, Actor: "karl", Content: "one"},
	{Pos: 2, OffsetMs: 3000, DurationMs: 3000, Actor: "ricky", Content: "two"},
	{Pos: 3, OffsetMs: 6000, DurationMs: 12000, Actor: "karl", Content: "three"},
	{Pos: 4, OffsetMs: 18000, DurationMs: 1000, Actor: "ricky", Content: "four"},
}

func TestGifModeRejectsSelectionThatIsTooLong(t *testing.T) {
	command, session, discord := newTestSearchCommand(t, &stubTranscriptClient{dialog: gifTestDialog}, "")

	// the third line is long enough that it can't be added to a gif with the other two
	state := ScrimpState{EpisodeID: "ep-xfm-S1E01", StartLine: 1, EndLine: 2, ContentModifier: ContentModifierGifOnly}
	requests := pressButton(t, command, session, discord, state, StateUpdate{Type: StateUpdateAddNextLine})

	// the existing preview must be left alone and the user told why
	if len(requests) != 1 || requests[0].method != http.MethodPost {
		t.Fatalf("expected a single message to be posted, got %+v", requests)
	}
	var sent struct {
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(requests[0].body, &sent); err != nil {
		t.Fatal(err)
	}
	if want := "Request failed with error: the selection is too long for a gif (max 15s)"; sent.Data.Content != want {
		t.Errorf("posted %q, want %q", sent.Data.Content, want)
	}
}

func TestGifModePreviewsMultipleLines(t *testing.T) {
	var requested string
	media := httptest.NewServer(http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
		requested = req.URL.RequestURI()
		resp.Header().Set("Content-Type", "image/gif")
		_, _ = resp.Write([]byte("GIF89a"))
	}))
	defer media.Close()

	command, session, discord := newTestSearchCommand(t, &stubTranscriptClient{dialog: gifTestDialog}, media.URL)

	state := ScrimpState{EpisodeID: "ep-xfm-S1E01", StartLine: 1, EndLine: 2, ContentModifier: ContentModifierGifOnly}
	requests := pressButton(t, command, session, discord, state, StateUpdate{Type: StateUpdateSetContentModifier, Value: fmt.Sprint(ContentModifierGifOnly)})

	// the placeholder is posted and then replaced by the preview
	methods := make([]string, 0, len(requests))
	for _, request := range requests {
		methods = append(methods, request.method)
	}
	if !slices.Equal(methods, []string{http.MethodPost, http.MethodPatch}) {
		t.Fatalf("expected the preview to be posted then edited, got requests %v", methods)
	}

	if want := "/dl/media/xfm-S1E01.gif?pos=1-2"; requested != want {
		t.Errorf("requested gif %q, want %q", requested, want)
	}

	var edited struct {
		Content string `json:"content"`
		Rows    []struct {
			Buttons []struct {
				Label string `json:"label"`
			} `json:"components"`
		} `json:"components"`
	}
	if err := json.Unmarshal(requests[len(requests)-1].body, &edited); err != nil {
		t.Fatal(err)
	}
	var labels []string
	for _, row := range edited.Rows {
		for _, button := range row.Buttons {
			labels = append(labels, button.Label)
		}
	}
	want := []string{
		"Shift Dialog Backwards", "Shift Dialog Forward", "Add Previous Line", "Add Next Line",
		"Trim First Line", "Trim Last Line",
		"Post", "Normal mode", "Randomize image", "Edit Text",
	}
	if !slices.Equal(labels, want) {
		t.Errorf("preview buttons = %v, want %v", labels, want)
	}
}

func newTestSearchCommand(t *testing.T, transcriptClient api.TranscriptServiceClient, webUrl string) (*SearchCommand, *discordgo.Session, *discordStub) {
	t.Helper()
	discord := &discordStub{}
	session, err := discordgo.New("Bot test-token")
	if err != nil {
		t.Fatal(err)
	}
	session.Client = &http.Client{Transport: roundTripFunc(discord.roundTrip)}
	command := &SearchCommand{
		logger:              zap.NewNop(),
		session:             session,
		webUrl:              webUrl,
		transcriptApiClient: transcriptClient,
	}
	return command, session, discord
}

// pressButton dispatches a press of one of the preview buttons the same way the bot does
// and returns everything that was sent to discord as a result.
func pressButton(
	t *testing.T,
	command *SearchCommand,
	session *discordgo.Session,
	discord *discordStub,
	state ScrimpState,
	update StateUpdate,
) []discordRequest {
	t.Helper()

	return dispatch(t, command, session, discord, command.ButtonHandlers(), string(ActionUpdateState), testInteraction(
		discordgo.InteractionMessageComponent,
		fmt.Sprintf("%s:%s", command.Name(), update.CustomID()),
		state,
		nil,
	))
}

// openDialogEdit dispatches a press of the button that opens the dialog used to edit text.
func openDialogEdit(t *testing.T, command *SearchCommand, session *discordgo.Session, discord *discordStub, state ScrimpState) []discordRequest {
	t.Helper()

	return dispatch(t, command, session, discord, command.ButtonHandlers(), string(ActionOpenDialogEditModal), testInteraction(
		discordgo.InteractionMessageComponent,
		fmt.Sprintf("%s:%s", command.Name(), ActionOpenDialogEditModal),
		state,
		nil,
	))
}

// submitDialogEdit dispatches the submission of the dialog used to edit text with the given
// text typed into it.
func submitDialogEdit(t *testing.T, command *SearchCommand, session *discordgo.Session, discord *discordStub, state ScrimpState, text string) []discordRequest {
	t.Helper()

	return dispatch(t, command, session, discord, command.ModalHandlers(), string(ActionDialogEdit), testInteraction(
		discordgo.InteractionModalSubmit,
		fmt.Sprintf("%s:%s", command.Name(), ActionDialogEdit),
		state,
		map[string]any{
			"components": []any{
				map[string]any{
					"type": 1,
					"components": []any{
						map[string]any{"type": 4, "custom_id": "dialog", "value": text},
					},
				},
			},
		},
	))
}

// testInteraction is an interaction with the preview message it concerns, as discord sends
// it to the bot. data holds the fields of the interaction data other than the custom id.
func testInteraction(kind discordgo.InteractionType, customID string, state ScrimpState, data map[string]any) map[string]any {
	return testInteractionOn(kind, customID, state.String(), data)
}

// testInteractionOn is testInteraction for a message with the given content.
func testInteractionOn(kind discordgo.InteractionType, customID string, content string, data map[string]any) map[string]any {
	if data == nil {
		data = map[string]any{}
	}
	data["custom_id"] = customID
	return map[string]any{
		"id":             "interaction",
		"application_id": "application",
		"token":          "token",
		"type":           int(kind),
		"member":         map[string]any{"user": map[string]any{"id": "1", "username": "tester", "discriminator": "0"}},
		"message":        map[string]any{"id": "message", "content": content},
		"data":           data,
	}
}

// dispatch sends an interaction to one of the command's handlers the same way the bot does
// and returns everything that was sent to discord as a result.
func dispatch(
	t *testing.T,
	command *SearchCommand,
	session *discordgo.Session,
	discord *discordStub,
	handlers discord.InteractionHandlers,
	key string,
	raw map[string]any,
) []discordRequest {
	t.Helper()

	encoded, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	interaction := &discordgo.Interaction{}
	if err := json.Unmarshal(encoded, interaction); err != nil {
		t.Fatal(err)
	}
	created := &discordgo.InteractionCreate{Interaction: interaction}

	customID := raw["data"].(map[string]any)["custom_id"].(string)
	arg := strings.TrimPrefix(customID, fmt.Sprintf("%s:%s:", command.Name(), key))
	if err := handlers[key](session, created, arg); err != nil {
		common.RespondError(command.logger, session, created, err)
	}

	discord.mu.Lock()
	defer discord.mu.Unlock()
	return slices.Clone(discord.requests)
}

// stubTranscriptClient answers dialog requests the same way the real service does i.e. by position.
type stubTranscriptClient struct {
	api.TranscriptServiceClient
	dialog []*api.Dialog
}

func (c *stubTranscriptClient) GetTranscriptDialog(_ context.Context, in *api.GetTranscriptDialogRequest, _ ...grpc.CallOption) (*api.TranscriptDialog, error) {
	out := &api.TranscriptDialog{
		TranscriptMeta:    &api.ShortTranscript{Id: "ep-xfm-S1E01", ShortId: "xfm-S1E01"},
		MaxDialogPosition: int32(len(c.dialog)),
	}
	for _, d := range c.dialog {
		if d.Pos >= in.Range.Start && d.Pos <= in.Range.End {
			out.Dialog = append(out.Dialog, d)
		}
	}
	if len(out.Dialog) == 0 {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return out, nil
}

type discordRequest struct {
	method string
	body   []byte // the json payload of the request
}

// discordStub stands in for the discord API so that interaction handlers can be
// exercised without a real bot session.
type discordStub struct {
	mu       sync.Mutex
	requests []discordRequest
}

func (d *discordStub) roundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	// requests with attachments are multipart with the json payload as the first part
	if mediaType, params, parseErr := mime.ParseMediaType(req.Header.Get("Content-Type")); parseErr == nil && strings.HasPrefix(mediaType, "multipart/") {
		part, err := multipart.NewReader(bytes.NewReader(body), params["boundary"]).NextPart()
		if err != nil {
			return nil, err
		}
		if body, err = io.ReadAll(part); err != nil {
			return nil, err
		}
	}

	d.mu.Lock()
	d.requests = append(d.requests, discordRequest{method: req.Method, body: body})
	d.mu.Unlock()

	status, responseBody := http.StatusNoContent, []byte(nil)
	if req.Method == http.MethodPatch {
		// edits are expected to return the edited message
		status, responseBody = http.StatusOK, []byte("{}")
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(responseBody)),
		Request:    req,
	}, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// gifServer stands in for the server that renders gifs and records what was asked of it.
type gifServer struct {
	*httptest.Server
	mu   sync.Mutex
	urls []*url.URL
}

func newGifServer(t *testing.T) *gifServer {
	t.Helper()

	server := &gifServer{}
	server.Server = httptest.NewServer(http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
		server.mu.Lock()
		server.urls = append(server.urls, req.URL)
		server.mu.Unlock()
		resp.Header().Set("Content-Type", "image/gif")
		_, _ = resp.Write([]byte("GIF89a"))
	}))
	t.Cleanup(server.Close)
	return server
}

// requested returns the query of each gif asked for so far, oldest first.
func (s *gifServer) requested() []url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()

	queries := make([]url.Values, len(s.urls))
	for i, requested := range s.urls {
		queries[i] = requested.Query()
	}
	return queries
}

// sentContent returns the content of the single message the bot sent to discord, whether that
// was a response to an interaction or an edit of the preview.
func sentContent(t *testing.T, requests []discordRequest) string {
	t.Helper()

	if len(requests) != 1 {
		t.Fatalf("expected a single request to discord, got %d", len(requests))
	}
	var asEdit struct {
		Content string `json:"content"`
	}
	var asResponse struct {
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(requests[0].body, &asEdit); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(requests[0].body, &asResponse); err != nil {
		t.Fatal(err)
	}
	if asResponse.Data.Content != "" {
		return asResponse.Data.Content
	}
	return asEdit.Content
}

// lastPreview returns the state and content of the last message sent to discord, which must
// be an updated preview.
func lastPreview(t *testing.T, requests []discordRequest) (ScrimpState, string) {
	t.Helper()

	var edit struct {
		Content string `json:"content"`
	}
	if len(requests) == 0 {
		t.Fatal("nothing was sent to discord")
	}
	if err := json.Unmarshal(requests[len(requests)-1].body, &edit); err != nil {
		t.Fatal(err)
	}
	state, err := extractStateFromBody[ScrimpState](&discordgo.Message{Content: edit.Content})
	if err != nil {
		t.Fatalf("the message sent to discord holds no state: %v", err)
	}
	return *state, edit.Content
}

func (d *discordStub) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests = nil
}

func TestSplitDialogText(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []string
	}{
		{
			name: "the separator divides one line of dialog from the next",
			text: "one\n---\ntwo",
			want: []string{"one", "two"},
		},
		{
			name: "a line of dialog may hold several lines of text",
			text: "one\ncontinues\n---\ntwo",
			want: []string{"one\ncontinues", "two"},
		},
		{
			name: "text around the separators is trimmed",
			text: "  one \n\n---\n\ntwo\n",
			want: []string{"one", "two"},
		},
		{
			name: "the separator is recognised with space around it",
			text: "one\n --- \ntwo",
			want: []string{"one", "two"},
		},
		{
			name: "dashes within a line are not a separator",
			text: "one---way\n---\ntwo",
			want: []string{"one---way", "two"},
		},
		{
			name: "windows line endings are handled",
			text: "one\r\n---\r\ntwo",
			want: []string{"one", "two"},
		},
		{
			name: "an empty dialog is a single empty line",
			text: "",
			want: []string{""},
		},
		{
			name: "a line whose text was removed is empty",
			text: "one\n---\n---\ntwo",
			want: []string{"one", "", "two"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitDialogText(tt.text); !slices.Equal(got, tt.want) {
				t.Errorf("splitDialogText() = %q, want %q", got, tt.want)
			}
		})
	}
}

var editedGifState = ScrimpState{
	EpisodeID:       "ep-xfm-S1E01",
	StartLine:       1,
	EndLine:         2,
	ContentModifier: ContentModifierGifOnly,
}

func TestEditTextOpensADialogWithTheLinesOfTheSelection(t *testing.T) {
	gifs := newGifServer(t)
	command, session, discord := newTestSearchCommand(t, &stubTranscriptClient{dialog: gifTestDialog}, gifs.URL)

	// the first line has been edited already and must be shown with its edited text
	state := editedGifState
	state.DialogOverride = map[int32]string{1: "changed"}
	requests := openDialogEdit(t, command, session, discord, state)

	if len(requests) != 1 {
		t.Fatalf("expected a single response, got %d", len(requests))
	}
	var modal struct {
		Type int `json:"type"`
		Data struct {
			CustomID   string `json:"custom_id"`
			Title      string `json:"title"`
			Components []struct {
				Components []struct {
					CustomID  string `json:"custom_id"`
					Style     int    `json:"style"`
					MaxLength int    `json:"max_length"`
					Value     string `json:"value"`
				} `json:"components"`
			} `json:"components"`
		} `json:"data"`
	}
	if err := json.Unmarshal(requests[0].body, &modal); err != nil {
		t.Fatal(err)
	}
	if modal.Type != int(discordgo.InteractionResponseModal) {
		t.Errorf("responded with type %d, want a modal (%d)", modal.Type, discordgo.InteractionResponseModal)
	}
	if modal.Data.CustomID != "scrimp:de" || modal.Data.Title != "Edit Text" {
		t.Errorf("opened modal %q titled %q", modal.Data.CustomID, modal.Data.Title)
	}
	if len(modal.Data.Components) != 1 || len(modal.Data.Components[0].Components) != 1 {
		t.Fatalf("expected the modal to hold a single text box, got %s", requests[0].body)
	}
	input := modal.Data.Components[0].Components[0]
	if input.Value != "changed\n---\ntwo" {
		t.Errorf("the dialog holds %q, want the text of each line separated by ---", input.Value)
	}
	if input.Style != int(discordgo.TextInputParagraph) {
		t.Errorf("the dialog is a text box of style %d, want a paragraph (%d)", input.Style, discordgo.TextInputParagraph)
	}
	if input.MaxLength != gif.MaxTextLength {
		t.Errorf("the dialog takes up to %d characters, want %d", input.MaxLength, gif.MaxTextLength)
	}

	// nothing is asked of the server until an edit is submitted
	if requested := gifs.requested(); len(requested) != 0 {
		t.Errorf("asked the server for %v before any edit was submitted", requested)
	}
}

func TestEditTextIsRefusedForADialogThatIsTooLong(t *testing.T) {
	long := []*api.Dialog{{Pos: 1, OffsetMs: 0, DurationMs: 1000, Actor: "karl", Content: strings.Repeat("a", gif.MaxTextLength+1)}}
	command, session, discord := newTestSearchCommand(t, &stubTranscriptClient{dialog: long}, "")

	state := editedGifState
	state.EndLine = 1
	requests := openDialogEdit(t, command, session, discord, state)

	// no modal can hold the dialog, so the user is told and nothing else happens
	if content := sentContent(t, requests); content != "Request failed with error: the selected dialog is too long to edit (max 2000 bytes)" {
		t.Errorf("sent %q", content)
	}
}

func TestEditingTextSendsItWithTheRequestForTheGifAndKeepsItForThePreview(t *testing.T) {
	gifs := newGifServer(t)
	command, session, discord := newTestSearchCommand(t, &stubTranscriptClient{dialog: gifTestDialog}, gifs.URL)

	requests := submitDialogEdit(t, command, session, discord, editedGifState, " UNO \n---\ntwo")

	// the preview is replaced
	if len(requests) != 2 || requests[0].method != http.MethodPost || requests[1].method != http.MethodPatch {
		t.Fatalf("expected the preview to be posted then edited, got %+v", requests)
	}

	// the gif is asked for with the text of every line, as the lines keep their order
	requested := gifs.requested()
	if len(requested) != 1 {
		t.Fatalf("asked the server for %d gifs, want 1", len(requested))
	}
	if got := requested[0]["text"]; !slices.Equal(got, []string{"UNO", "two"}) {
		t.Errorf("asked for a gif with text %q, want the text of each line", got)
	}
	if got := requested[0].Get("pos"); got != "1-2" {
		t.Errorf("asked for a gif of positions %q, want 1-2", got)
	}

	// only the line that differs from the transcript is kept
	preview, content := lastPreview(t, requests)
	if !maps.Equal(preview.DialogOverride, map[int32]string{1: "UNO"}) {
		t.Errorf("the preview keeps the edited lines %v, want only the line that was changed", preview.DialogOverride)
	}
	if preview.StartLine != editedGifState.StartLine || preview.EndLine != editedGifState.EndLine || preview.ContentModifier != editedGifState.ContentModifier {
		t.Errorf("the edit changed the rest of the selection: %+v", preview)
	}

	// and viewers of the gif are told that its text is not the transcript's
	if description := deleteStateFromContent(content); !strings.Contains(description, "(edited)") {
		t.Errorf("the preview says %q, want it to say that the gif was edited", description)
	}
}

func TestEditingTextIsRefusedWhenTheNumberOfLinesChanges(t *testing.T) {
	gifs := newGifServer(t)
	command, session, discord := newTestSearchCommand(t, &stubTranscriptClient{dialog: gifTestDialog}, gifs.URL)

	requests := submitDialogEdit(t, command, session, discord, editedGifState, "one\n---\ntwo\n---\nthree")

	// the preview is left alone and the user told why
	if requested := gifs.requested(); len(requested) != 0 {
		t.Errorf("asked the server for a gif: %v", requested)
	}
	if content := sentContent(t, requests); content != "Request failed with error: the number of lines must stay at 2" {
		t.Errorf("sent %q", content)
	}
}

func TestEditingTextIsRefusedWhenThereIsTooMuchOfItForAGif(t *testing.T) {
	gifs := newGifServer(t)
	command, session, discord := newTestSearchCommand(t, &stubTranscriptClient{dialog: gifTestDialog}, gifs.URL)

	// the dialog accepts up to 2000 characters, but characters outside ascii need more than
	// one byte each and it is bytes that the request for the gif is limited by
	text := strings.Repeat("é", 1100) + "\n---\ntwo"
	requests := submitDialogEdit(t, command, session, discord, editedGifState, text)

	if requested := gifs.requested(); len(requested) != 0 {
		t.Errorf("asked the server for a gif: %v", requested)
	}
	if content := sentContent(t, requests); content != fmt.Sprintf("Request failed with error: the text is too long for a gif (max %d bytes)", gif.MaxTextLength) {
		t.Errorf("sent %q", content)
	}
}

func TestEditingTextIsRefusedWhenItDoesNotFitInTheMessage(t *testing.T) {
	gifs := newGifServer(t)
	command, session, discord := newTestSearchCommand(t, &stubTranscriptClient{dialog: gifTestDialog}, gifs.URL)

	// short enough for a gif, but too long for the preview message that has to hold it
	text := strings.Repeat("a", maxStateLength) + "\n---\ntwo"
	requests := submitDialogEdit(t, command, session, discord, editedGifState, text)

	if requested := gifs.requested(); len(requested) != 0 {
		t.Errorf("asked the server for a gif: %v", requested)
	}
	if content := sentContent(t, requests); content != fmt.Sprintf("Request failed with error: the edited text is too long to store (max %d bytes)", maxStateLength) {
		t.Errorf("sent %q", content)
	}
}

func TestEditedTextStaysWithItsLineWhenTheSelectionChanges(t *testing.T) {
	gifs := newGifServer(t)
	// short lines, so that any three of them fit in a gif
	dialog := []*api.Dialog{
		{Pos: 1, OffsetMs: 0, DurationMs: 2000, Actor: "karl", Content: "one"},
		{Pos: 2, OffsetMs: 2000, DurationMs: 2000, Actor: "ricky", Content: "two"},
		{Pos: 3, OffsetMs: 4000, DurationMs: 2000, Actor: "karl", Content: "three"},
		{Pos: 4, OffsetMs: 6000, DurationMs: 2000, Actor: "ricky", Content: "four"},
	}
	command, session, discord := newTestSearchCommand(t, &stubTranscriptClient{dialog: dialog}, gifs.URL)

	// the second line is edited
	state := editedGifState
	state.StartLine, state.EndLine = 2, 2
	state.DialogOverride = map[int32]string{2: "TWO"}

	// lines added before or after it leave the edit where it was
	requests := pressButton(t, command, session, discord, state, StateUpdate{Type: StateUpdateAddPreviousLine})
	preview, _ := lastPreview(t, requests)
	if preview.StartLine != 1 || preview.EndLine != 2 || !maps.Equal(preview.DialogOverride, map[int32]string{2: "TWO"}) {
		t.Fatalf("after adding a line before the preview is %+v", preview)
	}
	requests = pressButton(t, command, session, discord, preview, StateUpdate{Type: StateUpdateAddNextLine})
	preview, _ = lastPreview(t, requests)
	if preview.StartLine != 1 || preview.EndLine != 3 || !maps.Equal(preview.DialogOverride, map[int32]string{2: "TWO"}) {
		t.Fatalf("after adding a line after the preview is %+v", preview)
	}
	requested := gifs.requested()
	if got := requested[len(requested)-1]["text"]; !slices.Equal(got, []string{"one", "TWO", "three"}) {
		t.Errorf("asked for a gif with text %q, want the edited line still second", got)
	}

	// and so does removing the line before it
	requests = pressButton(t, command, session, discord, preview, StateUpdate{Type: StateUpdateTrimFirstLine})
	preview, _ = lastPreview(t, requests)
	if preview.StartLine != 2 || preview.EndLine != 3 || !maps.Equal(preview.DialogOverride, map[int32]string{2: "TWO"}) {
		t.Fatalf("after trimming the first line the preview is %+v", preview)
	}
	requested = gifs.requested()
	if got := requested[len(requested)-1]["text"]; !slices.Equal(got, []string{"TWO", "three"}) {
		t.Errorf("asked for a gif with text %q, want the edited line now first", got)
	}
	if got := requested[len(requested)-1].Get("pos"); got != "2-3" {
		t.Errorf("asked for a gif of positions %q, want 2-3", got)
	}

	// once the edited line is no longer selected the gif is one of the transcript's own text
	// again, but the edit is waiting for the line to come back
	requests = pressButton(t, command, session, discord, preview, StateUpdate{Type: StateUpdateTrimFirstLine})
	var content string
	preview, content = lastPreview(t, requests)
	if !maps.Equal(preview.DialogOverride, map[int32]string{2: "TWO"}) {
		t.Errorf("the edit of the line was dropped with the line: %+v", preview.DialogOverride)
	}
	requested = gifs.requested()
	if requested[len(requested)-1].Has("text") {
		t.Errorf("asked for a gif with text %q, want the transcript's own as no selected line is edited", requested[len(requested)-1]["text"])
	}
	if description := deleteStateFromContent(content); strings.Contains(description, "(edited)") {
		t.Errorf("the preview says %q, want no mention of an edit", description)
	}

	pressButton(t, command, session, discord, preview, StateUpdate{Type: StateUpdateAddPreviousLine})
	requested = gifs.requested()
	if got := requested[len(requested)-1]["text"]; !slices.Equal(got, []string{"TWO", "three"}) {
		t.Errorf("asked for a gif with text %q after the line came back, want its edit back too", got)
	}
}

func TestRestoringTheOriginalTextUndoesAnEdit(t *testing.T) {
	gifs := newGifServer(t)
	command, session, discord := newTestSearchCommand(t, &stubTranscriptClient{dialog: gifTestDialog}, gifs.URL)

	state := editedGifState
	state.DialogOverride = map[int32]string{1: "UNO"}
	requests := submitDialogEdit(t, command, session, discord, state, "one\n---\ntwo")

	// no line differs from the transcript any more, so none is kept as edited
	preview, content := lastPreview(t, requests)
	if len(preview.DialogOverride) != 0 {
		t.Errorf("the preview keeps edited lines %v, want none", preview.DialogOverride)
	}
	if requested := gifs.requested(); requested[len(requested)-1].Has("text") {
		t.Errorf("asked for a gif with text %q, want the transcript's own", requested[len(requested)-1]["text"])
	}
	if description := deleteStateFromContent(content); strings.Contains(description, "(edited)") {
		t.Errorf("the preview says %q, want no mention of an edit", description)
	}
}

func TestAPostedGifSaysThatItsTextWasEdited(t *testing.T) {
	gifs := newGifServer(t)
	command, session, discord := newTestSearchCommand(t, &stubTranscriptClient{dialog: gifTestDialog}, gifs.URL)

	requests := submitDialogEdit(t, command, session, discord, editedGifState, "UNO\n---\ntwo")
	_, preview := lastPreview(t, requests)

	// posting repeats the preview's message without the state stored in it
	discord.reset()
	posted := dispatch(t, command, session, discord, command.ButtonHandlers(), string(ActionCompleteQuery), testInteractionOn(
		discordgo.InteractionMessageComponent,
		fmt.Sprintf("%s:%s", command.Name(), ActionCompleteQuery),
		preview,
		nil,
	))
	content := sentContent(t, posted)
	if strings.Contains(content, "||") {
		t.Errorf("the state was posted: %q", content)
	}
	if !strings.Contains(content, "(edited)") {
		t.Errorf("the posted message %q does not say that the text was edited", content)
	}
}
