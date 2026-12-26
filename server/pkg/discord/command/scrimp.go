package command

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"github.com/warmans/rsk-search/gen/api"
	"github.com/warmans/rsk-search/pkg/discord"
	"github.com/warmans/rsk-search/pkg/discord/common"
	"github.com/warmans/rsk-search/pkg/filter"
	"github.com/warmans/rsk-search/pkg/gif"
	"github.com/warmans/rsk-search/pkg/searchterms"
	"github.com/warmans/rsk-search/pkg/util"
	"go.uber.org/zap"
)

type stateOpt func(c *ScrimpState)

func withModifier(mod ContentModifier) stateOpt {
	return func(c *ScrimpState) {
		c.ContentModifier = mod
	}
}

func withStartLine(pos int32) stateOpt {
	return func(c *ScrimpState) {
		c.StartLine = pos
	}
}
func withEndLine(pos int32) stateOpt {
	return func(c *ScrimpState) {
		c.EndLine = pos
	}
}

func withAudioShift(duration time.Duration) stateOpt {
	return func(c *ScrimpState) {
		c.AudioShift = duration
	}
}

func withAudioExtendOrTrim(duration time.Duration) stateOpt {
	return func(c *ScrimpState) {
		c.AudioExtendOrTrim = duration
	}
}

func withDialogOverride(override map[int32]string) stateOpt {
	return func(c *ScrimpState) {
		c.DialogOverride = override
	}
}

func withFileNameOverride(name string) stateOpt {
	return func(c *ScrimpState) {
		c.FileNameOverride = name
	}
}

type ScrimpState struct {
	EpisodeID         string           `json:"e,omitempty"`
	StartLine         int32            `json:"s,omitempty"`
	EndLine           int32            `json:"f,omitempty"`
	NumContextLines   int              `json:"c,omitempty"`
	AudioShift        time.Duration    `json:"as,omitempty"`
	AudioExtendOrTrim time.Duration    `json:"ae,omitempty"`
	ContentModifier   ContentModifier  `json:"t,omitempty"`
	DialogOverride    map[int32]string `json:"o,omitempty"`  // the text of lines edited for a gif, by line position
	FileNameOverride  string           `json:"fn,omitempty"` // the name given to the mp3, which is otherwise named after the dialog
}

func (c ScrimpState) String() string {
	return mustEncodeState(c)
}

func (c ScrimpState) withOption(options ...stateOpt) ScrimpState {
	clone := &ScrimpState{
		EpisodeID:         c.EpisodeID,
		StartLine:         c.StartLine,
		EndLine:           c.EndLine,
		NumContextLines:   c.NumContextLines,
		ContentModifier:   c.ContentModifier,
		AudioShift:        c.AudioShift,
		AudioExtendOrTrim: c.AudioExtendOrTrim,
		DialogOverride:    c.DialogOverride,
		FileNameOverride:  c.FileNameOverride,
	}
	for _, v := range options {
		v(clone)
	}
	return *clone
}

// dialogText returns the text a line is given in a gif, which is the edited one if it has
// been edited.
func (c ScrimpState) dialogText(line *api.Dialog) string {
	if text, ok := c.DialogOverride[line.Pos]; ok {
		return text
	}
	return line.Content
}

// hasEditedDialog reports whether any of the selected lines has been edited. An edit stays
// with its line while the selection changes, so it only counts while that line is selected.
func (c ScrimpState) hasEditedDialog() bool {
	for position := range c.DialogOverride {
		if position >= c.StartLine && position <= c.EndLine {
			return true
		}
	}
	return false
}

// hasMP3 reports whether the selection is posted with an mp3.
func (c ScrimpState) hasMP3() bool {
	return c.ContentModifier == ContentModifierAudioOnly || c.ContentModifier == ContentModifierNone
}

const (
	// dialogSeparator divides one line of dialog from the next in the text they are edited in
	dialogSeparator = "---"

	// maxStateLength leaves room for the rest of the message the state is stored in, which
	// discord limits to 2000 characters
	maxStateLength = 1500
)

type Action string

const (
	ActionNone                  Action = ""
	ActionUpdateState           Action = "sta"
	ActionOpenAudioEditModal    Action = "oaem"
	ActionOpenDialogEditModal   Action = "odem"
	ActionOpenFileNameEditModal Action = "ofnem"
	ActionDialogEdit            Action = "de"
	ActionFileNameEdit          Action = "fne"
	ActionCompleteQuery         Action = "cfm"
	ActionEditAudio             Action = "se"
)

type ContentModifier uint8

const (
	ContentModifierNone ContentModifier = iota
	ContentModifierTextOnly
	ContentModifierAudioOnly
	ContentModifierGifOnly
)

type StateUpdateType string

const StateUpdateShiftDialogBackwards StateUpdateType = "sdb"
const StateUpdateShiftDialogForwards StateUpdateType = "sdf"
const StateUpdateAddPreviousLine StateUpdateType = "apl"
const StateUpdateAddNextLine StateUpdateType = "anl"
const StateUpdateTrimFirstLine StateUpdateType = "tfl"
const StateUpdateTrimLastLine StateUpdateType = "tll"
const StateUpdateAudioShift StateUpdateType = "as"
const StateUpdateAudioExtendTrim StateUpdateType = "aet"
const StateUpdateSetContentModifier StateUpdateType = "scm"
const StateUpdateSetCustom StateUpdateType = "sc"

type StateUpdate struct {
	Type  StateUpdateType `json:"t"`
	Value any             `json:"v"`
}

func (s StateUpdate) CustomID() string {
	enc, err := json.Marshal(s)
	if err != nil {
		panic(fmt.Sprintf("failed to encode state update: %s", err.Error()))
	}
	return fmt.Sprintf("%s:%s", ActionUpdateState, string(enc))
}

type searchResult struct {
	EpisodeID string `json:"e,omitempty"`
	StartLine int32  `json:"s,omitempty"`
	EndLine   int32  `json:"f,omitempty"`
}

func (s searchResult) String() string {
	b, err := json.Marshal(s)
	if err != nil {
		return ""
	}
	return string(b)
}

func (s searchResult) ToState() ScrimpState {
	return ScrimpState{
		EpisodeID:       s.EpisodeID,
		StartLine:       s.StartLine,
		EndLine:         s.EndLine,
		ContentModifier: ContentModifierTextOnly,
	}
}

func NewSearchCommand(
	logger *zap.Logger,
	session *discordgo.Session,
	webUrl string,
	transcriptApiClient api.TranscriptServiceClient,
	searchApiClient api.SearchServiceClient) *SearchCommand {
	return &SearchCommand{
		logger:              logger,
		session:             session,
		webUrl:              webUrl,
		transcriptApiClient: transcriptApiClient,
		searchApiClient:     searchApiClient,
	}

}

type SearchCommand struct {
	logger              *zap.Logger
	session             *discordgo.Session
	webUrl              string
	transcriptApiClient api.TranscriptServiceClient
	searchApiClient     api.SearchServiceClient
}

func (b *SearchCommand) Kind() discordgo.ApplicationCommandOptionType {
	return discordgo.ApplicationCommandOptionString
}

func (b *SearchCommand) Name() string {
	return "scrimp"
}

func (b *SearchCommand) Description() string {
	return "Search Scrimpton transcripts."
}

func (b *SearchCommand) Options() []*discordgo.ApplicationCommandOption {
	return []*discordgo.ApplicationCommandOption{
		{
			Name:         "query",
			Description:  "enter a partial quote",
			Type:         discordgo.ApplicationCommandOptionString,
			Required:     true,
			Autocomplete: true,
		},
	}
}

func (b *SearchCommand) ButtonHandlers() discord.InteractionHandlers {
	return discord.InteractionHandlers{
		string(ActionCompleteQuery):         b.queryComplete,
		string(ActionOpenAudioEditModal):    b.handleOpenAudioEditModal,
		string(ActionOpenDialogEditModal):   b.handleOpenDialogEditModal,
		string(ActionOpenFileNameEditModal): b.handleOpenFileNameEditModal,
		string(ActionUpdateState):           b.handleStateUpdate,
	}
}

func (b *SearchCommand) ModalHandlers() discord.InteractionHandlers {
	return discord.InteractionHandlers{
		string(ActionEditAudio):    b.handleAudioEdit,
		string(ActionDialogEdit):   b.handleDialogEdit,
		string(ActionFileNameEdit): b.handleFileNameEdit,
	}
}

func (b *SearchCommand) CommandHandlers() discord.InteractionHandlers {
	return discord.InteractionHandlers{
		b.Name(): b.queryBegin,
	}
}

func (b *SearchCommand) AutoCompleteHandler() discord.InteractionHandler {
	return b.handleAutocomplete
}

func (b *SearchCommand) MessageHandlers() discord.MessageHandlers {
	return discord.MessageHandlers{}
}

func (b *SearchCommand) handleAutocomplete(s *discordgo.Session, i *discordgo.InteractionCreate, args ...string) error {
	data := i.ApplicationCommandData()

	rawTerms := strings.TrimSpace(data.Options[0].StringValue())

	terms, err := searchterms.Parse(rawTerms)
	if err != nil {
		return err
	}
	if len(terms) == 0 {
		if err = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionApplicationCommandAutocompleteResult,
			Data: &discordgo.InteractionResponseData{
				Choices: []*discordgo.ApplicationCommandOptionChoice{},
			},
		}); err != nil {
			return err
		}
		return nil
	}

	filterString, err := filter.Print(searchterms.TermsToFilter(terms))
	if err != nil {
		return fmt.Errorf("failed to create filter: %w", err)
	}
	res, err := b.searchApiClient.PredictSearchTerm(
		context.Background(),
		&api.PredictSearchTermRequest{
			Query:          filterString,
			MaxPredictions: 25,
		},
	)
	if err != nil {
		return err
	}

	var choices []*discordgo.ApplicationCommandOptionChoice
	for _, v := range res.Predictions {
		if v.Actor == "" {
			continue
		}
		choices = append(choices, &discordgo.ApplicationCommandOptionChoice{
			Name: util.TrimToN(fmt.Sprintf("[%s] %s: %s", strings.TrimPrefix(v.Epid, "ep-"), v.Actor, v.Line), 100),
			Value: (&searchResult{
				EpisodeID: v.Epid,
				StartLine: v.Pos,
				EndLine:   v.Pos,
			}).String(),
		})
	}

	return s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionApplicationCommandAutocompleteResult,
		Data: &discordgo.InteractionResponseData{
			Choices: choices,
		},
	})
}

func (b *SearchCommand) queryBegin(s *discordgo.Session, i *discordgo.InteractionCreate, args ...string) error {

	selection := i.ApplicationCommandData().Options[0].StringValue()
	if selection == "" {
		return nil
	}

	result := &searchResult{}
	if err := json.Unmarshal([]byte(selection), result); err != nil {
		return fmt.Errorf("failed to decode selected result: %w", err)
	}

	return b.beginAudioResponse(s, i, result.ToState())
}

func (b *SearchCommand) queryComplete(s *discordgo.Session, i *discordgo.InteractionCreate, args ...string) error {

	state, err := extractStateFromBody[ScrimpState](i.Message)
	if err != nil {
		return err
	}

	if i.Type != discordgo.InteractionMessageComponent {
		return nil
	}
	// can we get the files of the existing message?
	var files []*discordgo.File
	if len(i.Message.Attachments) > 0 {
		attachment := i.Message.Attachments[0]
		image, err := http.Get(attachment.URL)
		if err != nil {
			return fmt.Errorf("failed to get original message attachment: %w", err)
		}
		defer func(Body io.ReadCloser) {
			_ = Body.Close()
		}(image.Body)

		files = append(files, &discordgo.File{
			Name:        attachment.Filename,
			Reader:      image.Body,
			ContentType: attachment.ContentType,
		})
	}

	content := i.Message.Content
	if state.ContentModifier == ContentModifierAudioOnly {
		username := "unknown"
		if i.Member != nil {
			username = i.Member.DisplayName()
		}
		content = fmt.Sprintf("Posted by %s", username)
	}

	interactionResponse := &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content:     deleteStateFromContent(content),
			Files:       files,
			Attachments: util.ToPtr([]*discordgo.MessageAttachment{}),
		},
	}

	if err := s.InteractionRespond(i.Interaction, interactionResponse); err != nil {
		return err
	}

	return nil
}

func (b *SearchCommand) updatePreview(s *discordgo.Session, i *discordgo.InteractionCreate, state ScrimpState) error {
	// this has to happen before the interaction is responded to so that a selection that is
	// too long for a gif can be rejected without replacing the current preview
	if state.ContentModifier == ContentModifierGifOnly {
		if err := b.checkGifSelection(state); err != nil {
			return err
		}
	}

	username := "unknown"
	if i.Member != nil {
		username = i.Member.DisplayName()
	}

	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content:     "Loading...",
			Components:  make([]discordgo.MessageComponent, 0),
			Files:       make([]*discordgo.File, 0),
			Attachments: util.ToPtr([]*discordgo.MessageAttachment{}),
		},
	}); err != nil {
		return err
	}

	interactionResponse, maxDialogOffset, cleanup, err := b.audioFileResponse(state, username, true)
	if err != nil {
		return err
	}
	defer cleanup()

	interactionResponse.Data.Components = b.buttons(state, maxDialogOffset)
	interactionResponse.Data.Flags = discordgo.MessageFlagsEphemeral

	_, err = s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content:    &interactionResponse.Data.Content,
		Files:      interactionResponse.Data.Files,
		Components: &interactionResponse.Data.Components,
	})

	if err != nil {
		return fmt.Errorf("failed to update preview: %w", err)
	}
	return nil
}

func (b *SearchCommand) beginAudioResponse(
	s *discordgo.Session,
	i *discordgo.InteractionCreate,
	state ScrimpState,
) error {
	username := "unknown"
	if i.Member != nil {
		username = i.Member.DisplayName()
	}

	interactionResponse, maxDialogOffset, cleanup, err := b.audioFileResponse(state, username, true)
	if err != nil {
		common.RespondError(b.logger, s, i, err)
		return err
	}
	defer cleanup()

	interactionResponse.Data.Flags = discordgo.MessageFlagsEphemeral
	interactionResponse.Data.Components = b.buttons(state, maxDialogOffset)
	err = s.InteractionRespond(i.Interaction, interactionResponse)
	if err != nil {
		b.logger.Error("failed to respond", zap.Error(err))
	}
	return nil
}

func (b *SearchCommand) buttons(state ScrimpState, maxDialogOffset int32) []discordgo.MessageComponent {

	editRow1 := []discordgo.MessageComponent{}
	if state.StartLine > 0 {
		editRow1 = append(editRow1, discordgo.Button{
			Label: "Shift Dialog Backwards",
			Emoji: &discordgo.ComponentEmoji{
				Name: "⏪",
			},
			Style: discordgo.SecondaryButton,
			CustomID: b.encodeCustomIDForStateUpdate(
				StateUpdate{Type: StateUpdateShiftDialogBackwards},
			),
		})
	}
	if state.StartLine+1 < maxDialogOffset {
		editRow1 = append(editRow1, discordgo.Button{
			Label: "Shift Dialog Forward",
			Emoji: &discordgo.ComponentEmoji{
				Name: "⏩",
			},
			Style: discordgo.SecondaryButton,
			CustomID: b.encodeCustomIDForStateUpdate(
				StateUpdate{Type: StateUpdateShiftDialogForwards},
			),
		})
	}
	if state.EndLine-state.StartLine < 25 {
		if state.StartLine > 0 {
			editRow1 = append(editRow1, discordgo.Button{
				// Label is what the user will see on the button.
				Label: "Add Previous Line",
				Emoji: &discordgo.ComponentEmoji{
					Name: "➕",
				},
				// Style provides coloring of the button. There are not so many styles tho.
				Style: discordgo.SecondaryButton,
				// CustomID is a thing telling Discord which data to send when this button will be pressed.
				CustomID: b.encodeCustomIDForStateUpdate(
					StateUpdate{Type: StateUpdateAddPreviousLine},
				),
			})
		}
		if state.EndLine+1 < maxDialogOffset {
			editRow1 = append(editRow1, discordgo.Button{
				// Label is what the user will see on the button.
				Label: "Add Next Line",
				Emoji: &discordgo.ComponentEmoji{
					Name: "➕",
				},
				// Style provides coloring of the button. There are not so many styles tho.
				Style: discordgo.SecondaryButton,
				// CustomID is a thing telling Discord which data to send when this button will be pressed.
				CustomID: b.encodeCustomIDForStateUpdate(
					StateUpdate{Type: StateUpdateAddNextLine},
				),
			})
		}
	}

	editRow2 := []discordgo.MessageComponent{}
	if state.EndLine-state.StartLine > 0 {
		editRow2 = append(editRow2, discordgo.Button{
			Label: "Trim First Line",
			Emoji: &discordgo.ComponentEmoji{
				Name: "✂",
			},
			Style: discordgo.SecondaryButton,
			CustomID: b.encodeCustomIDForStateUpdate(
				StateUpdate{Type: StateUpdateTrimFirstLine},
			),
		})
		editRow2 = append(editRow2, discordgo.Button{
			Label: "Trim Last Line",
			Emoji: &discordgo.ComponentEmoji{
				Name: "✂",
			},
			Style: discordgo.SecondaryButton,
			CustomID: b.encodeCustomIDForStateUpdate(
				StateUpdate{Type: StateUpdateTrimLastLine},
			),
		})
	}

	// audio is only enabled with these modifiers
	editRow3 := []discordgo.MessageComponent{}
	if state.hasMP3() {

		editRow3 = append(editRow3, discordgo.Button{
			Label: "Shift Audio Backwards 1s",
			Emoji: &discordgo.ComponentEmoji{
				Name: "⏪",
			},
			Style: discordgo.SecondaryButton,
			CustomID: b.encodeCustomIDForStateUpdate(
				StateUpdate{Type: StateUpdateAudioShift, Value: "-1s"},
			),
		})
		editRow3 = append(editRow3, discordgo.Button{
			Label: "Shift Audio Forward 1s",
			Emoji: &discordgo.ComponentEmoji{
				Name: "⏩",
			},
			Style: discordgo.SecondaryButton,
			CustomID: b.encodeCustomIDForStateUpdate(
				StateUpdate{Type: StateUpdateAudioShift, Value: "1s"},
			),
		})

		editRow3 = append(editRow3, discordgo.Button{
			Label: "Trim Audio 1s",
			Emoji: &discordgo.ComponentEmoji{
				Name: "✂",
			},
			Style: discordgo.SecondaryButton,
			CustomID: b.encodeCustomIDForStateUpdate(
				StateUpdate{Type: StateUpdateAudioExtendTrim, Value: "-1s"},
			),
		})

		editRow3 = append(editRow3, discordgo.Button{
			Label: "Extend Audio 1s",
			Emoji: &discordgo.ComponentEmoji{
				Name: "➕",
			},
			Style: discordgo.SecondaryButton,
			CustomID: b.encodeCustomIDForStateUpdate(
				StateUpdate{Type: StateUpdateAudioExtendTrim, Value: "1s"},
			),
		})

		editRow3 = append(editRow3, discordgo.Button{
			Label: "Custom",
			Style: discordgo.SecondaryButton,
			CustomID: fmt.Sprintf(
				"%s:%s",
				b.Name(),
				ActionOpenAudioEditModal,
			),
		})
	}

	buttons := []discordgo.MessageComponent{}
	if len(editRow1) > 0 {
		buttons = append(buttons, discordgo.ActionsRow{
			Components: editRow1,
		})
	}
	if len(editRow2) > 0 {
		buttons = append(buttons, discordgo.ActionsRow{
			Components: editRow2,
		})
	}
	if len(editRow3) > 0 {
		buttons = append(buttons, discordgo.ActionsRow{
			Components: editRow3,
		})
	}
	postButtons := discordgo.ActionsRow{
		Components: []discordgo.MessageComponent{
			discordgo.Button{
				Label:    "Post",
				Style:    discordgo.PrimaryButton,
				CustomID: fmt.Sprintf("%s:%s", b.Name(), ActionCompleteQuery),
			},
		},
	}
	if state.ContentModifier != ContentModifierGifOnly {
		if state.ContentModifier != ContentModifierNone {
			postButtons.Components = append(postButtons.Components, discordgo.Button{
				Label: "Audio & Text",
				Style: discordgo.SecondaryButton,
				CustomID: b.encodeCustomIDForStateUpdate(
					StateUpdate{Type: StateUpdateSetContentModifier, Value: fmt.Sprint(ContentModifierNone)},
				),
			})
		}
		if state.ContentModifier != ContentModifierAudioOnly {
			postButtons.Components = append(postButtons.Components, discordgo.Button{
				Label: "Audio Only",
				Emoji: &discordgo.ComponentEmoji{
					Name: "🔊",
				},
				Style: discordgo.SecondaryButton,
				CustomID: b.encodeCustomIDForStateUpdate(
					StateUpdate{Type: StateUpdateSetContentModifier, Value: fmt.Sprint(ContentModifierAudioOnly)},
				),
			})
		}
		if state.ContentModifier != ContentModifierTextOnly {
			postButtons.Components = append(postButtons.Components, discordgo.Button{
				Label: "Text Only",
				Emoji: &discordgo.ComponentEmoji{
					Name: "📄",
				},
				Style: discordgo.SecondaryButton,
				CustomID: b.encodeCustomIDForStateUpdate(
					StateUpdate{Type: StateUpdateSetContentModifier, Value: fmt.Sprint(ContentModifierTextOnly)},
				),
			})
		}
	}
	if state.NumContextLines == 0 {
		if state.ContentModifier != ContentModifierGifOnly {
			postButtons.Components = append(postButtons.Components,
				discordgo.Button{
					Label: "GIF mode",
					Emoji: &discordgo.ComponentEmoji{
						Name: "📺",
					},
					Style: discordgo.SecondaryButton,
					CustomID: b.encodeCustomIDForStateUpdate(
						StateUpdate{Type: StateUpdateSetContentModifier, Value: fmt.Sprint(ContentModifierGifOnly)},
					),
				},
			)
		} else {
			postButtons.Components = append(postButtons.Components,
				discordgo.Button{
					Label: "Normal mode",
					Emoji: &discordgo.ComponentEmoji{
						Name: "📻",
					},
					Style: discordgo.SecondaryButton,
					CustomID: b.encodeCustomIDForStateUpdate(
						StateUpdate{Type: StateUpdateSetContentModifier, Value: fmt.Sprint(ContentModifierTextOnly)},
					),
				},
				discordgo.Button{
					Label: "Randomize image",
					Emoji: &discordgo.ComponentEmoji{
						Name: "📺",
					},
					Style: discordgo.SecondaryButton,
					CustomID: b.encodeCustomIDForStateUpdate(
						StateUpdate{Type: StateUpdateSetContentModifier, Value: fmt.Sprint(ContentModifierGifOnly)},
					),
				},
				discordgo.Button{
					Label: "Edit Text",
					Emoji: &discordgo.ComponentEmoji{
						Name: "📝",
					},
					// marked while any of the selected lines has been edited
					Style:    successButtonIfTrue(state.hasEditedDialog()),
					CustomID: fmt.Sprintf("%s:%s", b.Name(), ActionOpenDialogEditModal),
				},
			)
		}
	}
	if state.hasMP3() {
		postButtons.Components = append(postButtons.Components,
			discordgo.Button{
				Label: "Rename MP3",
				Emoji: &discordgo.ComponentEmoji{
					Name: "🏷️",
				},
				// marked while the mp3 has been given a name of its own
				Style:    successButtonIfTrue(state.FileNameOverride != ""),
				CustomID: fmt.Sprintf("%s:%s", b.Name(), ActionOpenFileNameEditModal),
			},
		)
	}

	buttons = append(buttons, postButtons)

	return buttons
}

func successButtonIfTrue(condition bool) discordgo.ButtonStyle {
	if condition {
		return discordgo.SuccessButton
	}
	return discordgo.SecondaryButton
}

func (b *SearchCommand) audioFileResponse(
	state ScrimpState,
	username string,
	isPreview bool,
) (*discordgo.InteractionResponse, int32, func(), error) {

	dialog, err := b.transcriptApiClient.GetTranscriptDialog(context.Background(), &api.GetTranscriptDialogRequest{
		Epid: state.EpisodeID,
		Range: &api.DialogRange{
			Start: state.StartLine,
			End:   state.EndLine,
		},
	})
	if err != nil {
		return nil, 0, func() {}, fmt.Errorf("failed to fetch selected line")
	}

	dialogFormatted := strings.Builder{}
	for _, d := range dialog.Dialog {
		switch d.Type {
		case api.Dialog_CHAT:
			if d.Actor == "" {
				fmt.Fprintf(&dialogFormatted, "\n> *%s*", d.Content)
			} else {
				if d.IsMatchedRow {
					fmt.Fprintf(&dialogFormatted, "\n> **%s:** %s", d.Actor, d.Content)
				} else {
					fmt.Fprintf(&dialogFormatted, "\n> **%s:** %s", d.Actor, d.Content)
				}
			}
		case api.Dialog_NONE:
			fmt.Fprintf(&dialogFormatted, "\n> *%s*", d.Content)
		case api.Dialog_SONG:
			fmt.Fprintf(&dialogFormatted, "\n> **SONG:** %s", d.Content)
		}
	}

	var content string
	var files []*discordgo.File
	cancelFunc := func() {}

	if state.ContentModifier == ContentModifierGifOnly {
		// the server renders the transcript's own text unless every line is given its text
		query := url.Values{"pos": {fmt.Sprintf("%d-%d", state.StartLine, state.EndLine)}}
		if state.hasEditedDialog() {
			for _, line := range dialog.Dialog {
				query.Add("text", state.dialogText(line))
			}
		}
		audioFileURL := fmt.Sprintf("%s/dl/media/%s.gif?%s", b.webUrl, dialog.TranscriptMeta.ShortId, query.Encode())
		resp, err := http.Get(audioFileURL)
		if err != nil {
			return nil, 0, func() {}, fmt.Errorf("failed to fetch selected line")
		}
		if resp.StatusCode != http.StatusOK {
			b.logger.Error("failed to fetch gif", zap.Error(err), zap.String("url", audioFileURL), zap.Int("status_code", resp.StatusCode))
			return nil, 0, func() {}, fmt.Errorf("failed to fetch gif: %s", resp.Status)
		}
		files = append(files, &discordgo.File{
			Name:        createFileName(dialog, "gif"),
			ContentType: "image/gif",
			Reader:      resp.Body,
		})
		cancelFunc = func() {
			_ = resp.Body.Close()
		}
		editedLabel := ""
		if state.hasEditedDialog() {
			editedLabel = " (edited)"
		}
		content = fmt.Sprintf(
			"`%s` @ `%s - %s`%s | [%s](%s) | Posted by %s",
			dialog.TranscriptMeta.Id,
			(time.Duration(dialog.Dialog[0].OffsetMs)).String(),
			(time.Duration(dialog.Dialog[len(dialog.Dialog)-1].OffsetMs + dialog.Dialog[len(dialog.Dialog)-1].DurationMs)).String(),
			editedLabel,
			strings.TrimPrefix(b.webUrl, "https://"),
			fmt.Sprintf("%s/ep/%s#pos-%d-%d", b.webUrl, state.EpisodeID, state.StartLine, state.EndLine),
			username,
		)
	} else {
		if state.ContentModifier != ContentModifierTextOnly {
			audioFileURL := fmt.Sprintf(
				"%s/dl/media/%s.mp3?ts=%d-%d&extend=%s&shift=%s",
				b.webUrl,
				dialog.TranscriptMeta.ShortId,
				dialog.Dialog[0].OffsetMs,
				dialog.Dialog[len(dialog.Dialog)-1].OffsetMs+dialog.Dialog[len(dialog.Dialog)-1].DurationMs,
				state.AudioExtendOrTrim.String(),
				state.AudioShift.String(),
			)
			resp, err := http.Get(audioFileURL)
			if err != nil {
				return nil, 0, func() {}, fmt.Errorf("failed to fetch selected line")
			}
			if resp.StatusCode != http.StatusOK {
				b.logger.Error("failed to fetch audio", zap.Error(err), zap.String("url", audioFileURL), zap.Int("status_code", resp.StatusCode))
				return nil, 0, func() {}, fmt.Errorf("failed to fetch audio: %s", resp.Status)
			}
			files = append(files, &discordgo.File{
				Name:        mp3FileName(state, dialog),
				ContentType: "audio/mpeg",
				Reader:      resp.Body,
			})
			cancelFunc = func() {
				_ = resp.Body.Close()
			}
		}

		audioModifierDescriptions := []string{}
		if state.AudioShift != 0 {
			audioModifierDescriptions = append(audioModifierDescriptions, fmt.Sprintf("[>> %s]", state.AudioShift))
		}
		if state.AudioExtendOrTrim != 0 {
			audioModifierDescriptions = append(audioModifierDescriptions, fmt.Sprintf("[++ %s]", state.AudioExtendOrTrim))
		}

		dialogText := fmt.Sprintf("%s\n\n", dialogFormatted.String())
		if state.ContentModifier == ContentModifierAudioOnly {
			dialogText = ""
		}
		content = fmt.Sprintf(
			"%s%s",
			dialogText,
			fmt.Sprintf(
				"`%s` @ `%s - %s %s` | [%s](%s) | Posted by %s",
				dialog.TranscriptMeta.Id,
				(time.Duration(dialog.Dialog[0].OffsetMs)).String(),
				(time.Duration(dialog.Dialog[len(dialog.Dialog)-1].OffsetMs+dialog.Dialog[len(dialog.Dialog)-1].DurationMs)).String(),
				strings.Join(audioModifierDescriptions, " "),
				strings.TrimPrefix(b.webUrl, "https://"),
				fmt.Sprintf("%s/ep/%s#pos-%d-%d", b.webUrl, state.EpisodeID, state.StartLine, state.EndLine),
				username,
			),
		)
	}

	if isPreview {
		content = fmt.Sprintf("%s\n%s", content, state.String())
	}

	return &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content:     content,
			Files:       files,
			Attachments: util.ToPtr([]*discordgo.MessageAttachment{}),
		},
	}, dialog.MaxDialogPosition, cancelFunc, nil
}

func (b *SearchCommand) encodeCustomIDForStateUpdate(opt StateUpdate) string {
	return fmt.Sprintf("%s:%s", b.Name(), opt.CustomID())
}

func (b *SearchCommand) handleOpenAudioEditModal(s *discordgo.Session, i *discordgo.InteractionCreate, args ...string) error {

	state, err := extractStateFromBody[ScrimpState](i.Message)
	if err != nil {
		return err
	}

	fields := []discordgo.MessageComponent{
		discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.TextInput{
					CustomID:    "shift",
					Label:       "Shift Audio",
					Placeholder: "-1s",
					Style:       discordgo.TextInputShort,
					Required:    true,
					MaxLength:   10,
					Value:       state.AudioShift.String(),
				},
			},
		},
		discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.TextInput{
					CustomID:    "extend",
					Label:       "Extend/Trim Audio",
					Placeholder: "2s",
					Style:       discordgo.TextInputShort,
					Required:    true,
					MaxLength:   10,
					Value:       state.AudioExtendOrTrim.String(),
				},
			},
		},
	}

	err = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID:   fmt.Sprintf("%s:%s", b.Name(), ActionEditAudio),
			Title:      "Edit Audio",
			Components: fields,
		},
	})
	if err != nil {
		return err
	}

	return nil
}

func (b *SearchCommand) handleStateUpdate(s *discordgo.Session, i *discordgo.InteractionCreate, args ...string) error {
	state, err := extractStateFromBody[ScrimpState](i.Message)
	if err != nil {
		return err
	}

	update := &StateUpdate{}
	if err := json.Unmarshal(
		[]byte(strings.TrimPrefix(args[0], fmt.Sprintf("%s:", ActionUpdateState))),
		update,
	); err != nil {
		return err
	}

	switch update.Type {
	case StateUpdateShiftDialogBackwards:
		return b.updatePreview(
			s,
			i,
			state.withOption(withEndLine(state.EndLine-1), withStartLine(state.StartLine-1)),
		)
	case StateUpdateShiftDialogForwards:
		return b.updatePreview(
			s,
			i,
			state.withOption(withEndLine(state.EndLine+1), withStartLine(state.StartLine+1)),
		)
	case StateUpdateAddPreviousLine:
		return b.updatePreview(
			s,
			i,
			state.withOption(
				withStartLine(state.StartLine-1),
			),
		)
	case StateUpdateAddNextLine:
		return b.updatePreview(
			s,
			i,
			state.withOption(
				withEndLine(state.EndLine+1),
			),
		)
	case StateUpdateTrimFirstLine:
		return b.updatePreview(
			s,
			i,
			state.withOption(withStartLine(state.StartLine+1)),
		)
	case StateUpdateTrimLastLine:
		return b.updatePreview(
			s,
			i,
			state.withOption(withEndLine(state.EndLine-1)),
		)
	case StateUpdateAudioShift:
		strVal, ok := update.Value.(string)
		if !ok {
			return fmt.Errorf("update had wrong type %T", update.Value)
		}
		duration, err := time.ParseDuration(strVal)
		if err != nil {
			return err
		}
		return b.updatePreview(
			s,
			i,
			state.withOption(withAudioShift(state.AudioShift+duration)),
		)
	case StateUpdateAudioExtendTrim:
		strVal, ok := update.Value.(string)
		if !ok {
			return fmt.Errorf("update had wrong type %T", update.Value)
		}
		duration, err := time.ParseDuration(strVal)
		if err != nil {
			return err
		}
		return b.updatePreview(
			s,
			i,
			state.withOption(withAudioExtendOrTrim(state.AudioExtendOrTrim+duration)),
		)
	case StateUpdateSetContentModifier:
		// encode as a string to stop it being interpreted as a float
		strVal, ok := update.Value.(string)
		if !ok {
			return fmt.Errorf("update had wrong type %T", update.Value)
		}
		modifier, err := strconv.ParseInt(strVal, 10, 8)
		if err != nil {
			return err
		}
		return b.updatePreview(
			s,
			i,
			state.withOption(withModifier(ContentModifier(uint8(modifier)))),
		)
	}

	return b.updatePreview(s, i, *state)
}

func (b *SearchCommand) handleAudioEdit(s *discordgo.Session, i *discordgo.InteractionCreate, args ...string) error {
	shiftStrVal := i.Interaction.ModalSubmitData().Components[0].(*discordgo.ActionsRow).Components[0].(*discordgo.TextInput).Value
	extendStrVal := i.Interaction.ModalSubmitData().Components[1].(*discordgo.ActionsRow).Components[0].(*discordgo.TextInput).Value

	var shift time.Duration
	var extend time.Duration
	var err error
	if shiftStrVal != "" {
		shift, err = time.ParseDuration(shiftStrVal)
		if err != nil {
			return fmt.Errorf("invalid shift value: %s", shiftStrVal)
		}
	}
	if extendStrVal != "" {
		extend, err = time.ParseDuration(extendStrVal)
		if err != nil {
			return fmt.Errorf("invalid extend value: %s", extendStrVal)
		}
	}
	state, err := extractStateFromBody[ScrimpState](i.Message)
	if err != nil {
		return err
	}

	if err := b.updatePreview(
		s,
		i,
		state.withOption(
			withAudioShift(shift),
			withAudioExtendOrTrim(extend),
		),
	); err != nil {
		return fmt.Errorf("failed to update preview: %w", err)
	}

	return nil
}

func (b *SearchCommand) handleOpenFileNameEditModal(s *discordgo.Session, i *discordgo.InteractionCreate, args ...string) error {

	state, err := extractStateFromBody[ScrimpState](i.Message)
	if err != nil {
		return err
	}

	return s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: fmt.Sprintf("%s:%s", b.Name(), ActionFileNameEdit),
			Title:    "Rename MP3",
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{
					Components: []discordgo.MessageComponent{
						discordgo.TextInput{
							CustomID:    "filename",
							Label:       "File Name",
							Placeholder: "Leave empty to name it after the dialog",
							Style:       discordgo.TextInputShort,
							Required:    false,
							MaxLength:   maxFileNameLength,
							Value:       state.FileNameOverride,
						},
					},
				},
			},
		},
	})
}

func (b *SearchCommand) handleFileNameEdit(s *discordgo.Session, i *discordgo.InteractionCreate, args ...string) error {
	state, err := extractStateFromBody[ScrimpState](i.Message)
	if err != nil {
		return err
	}
	name, err := fileNameOverride(i.Interaction.ModalSubmitData().Components[0].(*discordgo.ActionsRow).Components[0].(*discordgo.TextInput).Value)
	if err != nil {
		return err
	}

	return b.updatePreview(s, i, state.withOption(withFileNameOverride(name)))
}

// fetchDialog returns the dialog selected in a preview.
func (b *SearchCommand) fetchDialog(state ScrimpState) (*api.TranscriptDialog, error) {
	dialog, err := b.transcriptApiClient.GetTranscriptDialog(context.Background(), &api.GetTranscriptDialogRequest{
		Epid: state.EpisodeID,
		Range: &api.DialogRange{
			Start: state.StartLine,
			End:   state.EndLine,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to fetch selected line")
	}
	return dialog, nil
}

func (b *SearchCommand) handleOpenDialogEditModal(s *discordgo.Session, i *discordgo.InteractionCreate, args ...string) error {
	state, err := extractStateFromBody[ScrimpState](i.Message)
	if err != nil {
		return err
	}
	dialog, err := b.fetchDialog(*state)
	if err != nil {
		return err
	}

	// each line is shown with the text it currently has, so that an edit can be corrected
	text := make([]string, len(dialog.Dialog))
	for k, line := range dialog.Dialog {
		text[k] = state.dialogText(line)
	}
	value := strings.Join(text, "\n"+dialogSeparator+"\n")
	if len(value) > gif.MaxTextLength {
		return fmt.Errorf("the selected dialog is too long to edit (max %d bytes)", gif.MaxTextLength)
	}

	return s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: fmt.Sprintf("%s:%s", b.Name(), ActionDialogEdit),
			Title:    "Edit Text",
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{
					Components: []discordgo.MessageComponent{
						discordgo.TextInput{
							CustomID:  "dialog",
							Label:     "Dialog (separate lines with ---)",
							Style:     discordgo.TextInputParagraph,
							Required:  false,
							MaxLength: gif.MaxTextLength,
							Value:     value,
						},
					},
				},
			},
		},
	})
}

func (b *SearchCommand) handleDialogEdit(s *discordgo.Session, i *discordgo.InteractionCreate, args ...string) error {
	state, err := extractStateFromBody[ScrimpState](i.Message)
	if err != nil {
		return err
	}
	dialog, err := b.fetchDialog(*state)
	if err != nil {
		return err
	}
	text := splitDialogText(i.Interaction.ModalSubmitData().Components[0].(*discordgo.ActionsRow).Components[0].(*discordgo.TextInput).Value)
	if len(text) != len(dialog.Dialog) {
		return fmt.Errorf("the number of lines must stay at %d", len(dialog.Dialog))
	}

	// only lines that differ from the transcript are kept, so that restoring the original
	// text of a line undoes its edit
	override := map[int32]string{}
	for k, line := range dialog.Dialog {
		if text[k] != strings.TrimSpace(line.Content) {
			override[line.Pos] = text[k]
		}
	}
	if len(override) == 0 {
		override = nil
	}
	edited := state.withOption(withDialogOverride(override))

	// these checks have to happen before the interaction is responded to so that an edit that
	// can't be used is rejected without replacing the current preview. The text travels in the
	// request made for the gif, and the edited lines are stored in the message.
	length := 0
	for _, line := range dialog.Dialog {
		length += len(edited.dialogText(line))
	}
	if length > gif.MaxTextLength {
		return fmt.Errorf("the text is too long for a gif (max %d bytes)", gif.MaxTextLength)
	}
	if len(edited.String()) > maxStateLength {
		return fmt.Errorf("the edited text is too long to store (max %d bytes)", maxStateLength)
	}

	return b.updatePreview(s, i, edited)
}

// splitDialogText splits the text the dialog is edited in back into one entry per line. A
// line holding only the separator divides one line of dialog from the next.
func splitDialogText(text string) []string {
	lines := []string{""}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == dialogSeparator {
			lines = append(lines, "")
			continue
		}
		lines[len(lines)-1] += line + "\n"
	}
	for k, line := range lines {
		lines[k] = strings.TrimSpace(line)
	}
	return lines
}

func createFileName(dialog *api.TranscriptDialog, suffix string) string {
	if contentFilename := contentToFilename(dialog.Dialog[0].Content); contentFilename != "" {
		return fmt.Sprintf("%s.%s", contentFilename, suffix)
	}
	return fmt.Sprintf("%s-%d.%s", dialog.TranscriptMeta.Id, dialog.Dialog[0].Pos, suffix)
}

// mp3FileName is the name given to the mp3, which is the one chosen in the preview if it has
// been renamed.
func mp3FileName(state ScrimpState, dialog *api.TranscriptDialog) string {
	if state.FileNameOverride != "" {
		return fmt.Sprintf("%s.mp3", state.FileNameOverride)
	}
	return createFileName(dialog, "mp3")
}

const (
	// maxFileNameLength is the longest name the mp3 can be given
	maxFileNameLength = 80
)

// unsafeFileNameChars are the ones dropped from a name typed for the mp3: discord replaces
// them in the names of files and some of them can't be sent in one at all
var unsafeFileNameChars = regexp.MustCompile(`[^\p{L}\p{N}\s_.\-]`)
var letterOrDigit = regexp.MustCompile(`[\p{L}\p{N}]`)

// fileNameOverride is the name typed for the mp3 made into a file name without its extension.
// The extension is left off because the name is given one, so one typed at the end is dropped.
func fileNameOverride(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	name := raw
	if strings.HasSuffix(strings.ToLower(name), ".mp3") {
		name = name[:len(name)-len(".mp3")]
	}
	name = unsafeFileNameChars.ReplaceAllString(name, "")
	name = strings.TrimSpace(spaces.ReplaceAllString(metaWhitespace.ReplaceAllString(name, " "), " "))
	if utf8.RuneCountInString(name) > maxFileNameLength {
		name = strings.TrimSpace(string([]rune(name)[:maxFileNameLength]))
	}
	// an empty name leaves the mp3 named after the dialog, but a name must hold something
	// that can be a file name
	if raw != "" && !letterOrDigit.MatchString(name) {
		return "", fmt.Errorf("the name must contain a letter or digit")
	}
	return name, nil
}

func (b *SearchCommand) checkGifSelection(state ScrimpState) error {
	dialog, err := b.fetchDialog(state)
	if err != nil {
		return err
	}
	if !gifSelectionFits(gifLines(dialog.Dialog)) {
		return fmt.Errorf("the selection is too long for a gif (max %s)", gif.MaxDuration)
	}
	return nil
}

// gifSelectionFits reports whether every line can be shown in full in a single gif. A
// single line always fits because it is only ever cut off at the maximum gif duration.
func gifSelectionFits(lines []gif.Line) bool {
	_, truncated := gif.Plan(lines)
	return !truncated || len(lines) == 1
}

func gifLines(dialog []*api.Dialog) []gif.Line {
	lines := make([]gif.Line, 0, len(dialog))
	for _, d := range dialog {
		lines = append(lines, gif.Line{
			Actor: d.Actor,
			Text:  d.Content,
			Start: time.Duration(d.OffsetMs) * time.Millisecond,
			End:   time.Duration(d.OffsetMs+d.DurationMs) * time.Millisecond,
		})
	}
	return lines
}
