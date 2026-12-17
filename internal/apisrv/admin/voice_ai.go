package admin

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jekabolt/grbpwr-manager/internal/aiprov"
	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	voiceNotConfiguredMsg    = "voice input is not configured: " + openRouterNoKeyMsg
	voiceModelUnavailableMsg = "voice input is misconfigured: " + modelUnavailableAdviceMsg

	// maxVoiceSeconds is the recording cap the client shows ("/ 5:00"); the server holds it too,
	// read from the WAV header, so a client that skips its own timer still cannot send an hour.
	maxVoiceSeconds = 300
	// minVoiceMillis: anything shorter is a mis-tap, not speech worth a paid call.
	minVoiceMillis = 500
	// maxVoiceBytes caps the raw file: 5 min of 16 kHz mono 16-bit PCM is 9.6 MB; a recording at a
	// higher rate must stay inside the same byte budget (the client downsamples to 16 kHz).
	maxVoiceBytes = 10 << 20
	// maxConcurrentVoice: every call parks a goroutine (and up to 10 MB of audio) on a paid third
	// party for up to a minute; refused at once past this, like enhanceSem.
	maxConcurrentVoice = 4
	// voiceMaxTokens: 5 minutes of speech is ~1 000 words, said twice (raw + markdown).
	voiceMaxTokens = 8000

	voiceSystemPrompt = `You transcribe ONE dictated recording for a task tracker of a small clothing studio and return it twice.

The speaker talks mostly Russian with English words mixed in (product and brand names, sizes like s m l xl, words like allegro, tech card, deadline, sample). Write English words in Latin letters as they are normally spelled, Russian in Cyrillic. Numbers as digits.

Return ONE JSON object and nothing else:
{"raw": "...", "markdown": "..."}

raw — everything that was said, in order, word for word, with correct punctuation and capitalisation. Drop only filler sounds (э-э, м-м) and false starts the speaker immediately corrected. No summary, no additions.

markdown — the SAME words as raw, laid out as a tidy markdown note: paragraphs where the topic changes; a "- " list where the speaker enumerated items (e.g. "first…, second…", "нужно: коробки, ленты, наклейки"); "1." only when they gave an order; **bold** only for a short heading the speaker clearly said as one. Do not rephrase, translate, shorten or add anything; no title of your own, no commentary.

If nothing intelligible was said, return {"raw": "", "markdown": ""}.`
)

// TranscribeVoice turns one dictated recording into the raw transcript plus the same words as tidy
// markdown. It is a SUGGESTION and persists NOTHING: the client inserts the markdown at the cursor
// and the description's (or note's) own save writes it.
//
// THE AUDIO IS NEVER STORED: it lives in this request's memory and in the one provider call; it is
// not logged (lengths and duration only), not booked in the usage ledger beyond tokens and cost, and
// not part of any error the caller or the log sees.
//
// Degradation mirrors EnhanceText: no key → FailedPrecondition (the client shows
// «voice not connected»); a bad, empty, too short or too long recording → InvalidArgument before
// any call; too many in flight or over the per-admin hourly window → ResourceExhausted; a retired
// slug → FailedPrecondition; transport failure → Unavailable; an unreadable answer → Internal.
func (s *Server) TranscribeVoice(ctx context.Context, req *pb_admin.TranscribeVoiceRequest) (*pb_admin.TranscribeVoiceResponse, error) {
	const purpose = entity.AIPurposeVoiceMarkdown
	admin := strings.TrimSpace(authsrv.GetAdminUsername(ctx))
	if admin == "" {
		return nil, status.Error(codes.Unauthenticated, "this session has no account name — sign in again")
	}
	if !s.ai.Enabled(purpose) {
		return nil, s.aiOffRefusal(purpose, voiceNotConfiguredMsg)
	}
	audio := req.GetAudio()
	info, err := parseVoiceWAV(audio)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	select {
	case s.voiceSem <- struct{}{}:
		defer func() { <-s.voiceSem }()
	default:
		return nil, status.Error(codes.ResourceExhausted, "voice input is busy right now — try again in a moment")
	}
	if !s.voiceRuns.allow(tenant.Key(ctx, admin)) {
		return nil, status.Errorf(codes.ResourceExhausted,
			"this account has used voice input %d times in the last hour — try again later", enhancePerAdminCalls)
	}

	started := time.Now()
	res, err := s.ai.Chat(ctx, purpose, aiprov.ChatRequest{
		System:    voiceSystemPrompt,
		User:      "Transcribe the attached recording.",
		JSONMode:  true,
		MaxTokens: voiceMaxTokens,
		Audio:     &aiprov.AudioInput{Data: audio, Format: "wav"},
	})
	took := time.Since(started)
	model := s.aiModelOf(purpose, res)
	logAttrs := []any{
		slog.Int("audio_bytes", len(audio)), slog.Duration("audio_len", info.duration),
		slog.Duration("took", took), slog.String("model", model),
	}
	if err != nil {
		if refusal, ok := aiUncalledRefusal(err, voiceNotConfiguredMsg); ok {
			return nil, refusal
		}
		provider := s.aiProviderOf(purpose, res)
		// The class, not err.Error(): a provider that echoes the request would echo the audio.
		slog.Default().ErrorContext(ctx, "voice transcription failed", append(logAttrs,
			slog.String("err_class", enhanceErrClass(err)), slog.Bool("provider_engaged", aiprov.Engaged(err)),
			slog.String("provider", provider), slog.String("base_url", s.ai.BaseURL(provider)))...)
		if errors.Is(err, aiprov.ErrModelUnavailable) {
			return nil, aiModelRefusal(voiceModelUnavailableMsg, model)
		}
		if isEmptyModelAnswer(err) {
			return nil, status.Error(codes.Internal, "nothing was recognised — try again")
		}
		return nil, status.Error(codes.Unavailable, "voice input is unavailable right now — try again in a moment")
	}
	raw, md, perr := parseVoiceAnswer(res.Text)
	if perr != nil {
		slog.Default().ErrorContext(ctx, "voice transcription: unusable model answer",
			append(logAttrs, slog.Int("out_runes", utf8.RuneCountInString(res.Text)))...)
		return nil, status.Error(codes.Internal, "voice input returned an unreadable answer — try again")
	}
	if raw == "" && md == "" {
		slog.Default().InfoContext(ctx, "voice transcription: nothing recognised", logAttrs...)
		return nil, status.Error(codes.InvalidArgument, "nothing was recognised — speak closer to the mic and try again")
	}
	slog.Default().InfoContext(ctx, "transcribed voice", append(logAttrs,
		slog.Int("raw_runes", utf8.RuneCountInString(raw)), slog.Int("md_runes", utf8.RuneCountInString(md)))...)
	return &pb_admin.TranscribeVoiceResponse{Raw: raw, Markdown: md}, nil
}

// parseVoiceAnswer reads {"raw","markdown"}; a missing markdown falls back to raw (the words are what
// matter), a fence or prose around the object is tolerated.
func parseVoiceAnswer(text string) (raw, md string, err error) {
	obj, ok := aiprov.ExtractJSONObject(text)
	if !ok {
		return "", "", errors.New("no JSON object in the answer")
	}
	var v struct {
		Raw      string `json:"raw"`
		Markdown string `json:"markdown"`
	}
	if err := json.Unmarshal([]byte(obj), &v); err != nil {
		return "", "", fmt.Errorf("decode answer: %w", err)
	}
	raw = strings.TrimSpace(v.Raw)
	md = strings.TrimSpace(stripWrappingCodeFence(v.Markdown))
	if md == "" {
		md = raw
	}
	return raw, md, nil
}

type voiceWAVInfo struct {
	duration time.Duration
}

// parseVoiceWAV admits one RIFF/WAVE file of 16-bit PCM and reads its length from the header. The
// length check is the server's own cap; the client's timer is a convenience, not the fence.
func parseVoiceWAV(b []byte) (voiceWAVInfo, error) {
	if len(b) == 0 {
		return voiceWAVInfo{}, errors.New("recording is empty")
	}
	if len(b) > maxVoiceBytes {
		return voiceWAVInfo{}, fmt.Errorf("recording is too large (%d bytes, limit %d)", len(b), maxVoiceBytes)
	}
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return voiceWAVInfo{}, errors.New("recording is not a WAV file")
	}
	var (
		haveFmt              bool
		format, channels     uint16
		sampleRate, byteRate uint32
		bits                 uint16
		dataLen              int
		haveData             bool
	)
	// Every chunk is read and any ambiguity refused: one `fmt ` before one `data`, nothing else
	// repeated — a second fmt or data chunk could make a provider decode a longer recording than
	// the header this check read.
	for off := 12; off+8 <= len(b); {
		id := string(b[off : off+4])
		size := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		body := off + 8
		end := body + size
		if end > len(b) {
			if id != "data" {
				return voiceWAVInfo{}, errors.New("recording is a damaged WAV file")
			}
			// A header written before the length was known: take what is there.
			end = len(b)
		}
		switch id {
		case "fmt ":
			if haveFmt || haveData || end-body < 16 {
				return voiceWAVInfo{}, errors.New("recording is a damaged WAV file")
			}
			format = binary.LittleEndian.Uint16(b[body:])
			channels = binary.LittleEndian.Uint16(b[body+2:])
			sampleRate = binary.LittleEndian.Uint32(b[body+4:])
			byteRate = binary.LittleEndian.Uint32(b[body+8:])
			bits = binary.LittleEndian.Uint16(b[body+14:])
			haveFmt = true
		case "data":
			if !haveFmt || haveData {
				return voiceWAVInfo{}, errors.New("recording is a damaged WAV file")
			}
			dataLen = end - body
			haveData = true
		}
		off = end + (size & 1) // chunks are word-aligned
	}
	if !haveFmt || !haveData {
		return voiceWAVInfo{}, errors.New("recording is a damaged WAV file")
	}
	if format != 1 || bits != 16 || channels < 1 || channels > 2 || sampleRate < 8000 || sampleRate > 48000 ||
		byteRate != sampleRate*uint32(channels)*2 {
		return voiceWAVInfo{}, errors.New("recording must be 16-bit PCM WAV")
	}
	d := time.Duration(int64(dataLen) * int64(time.Second) / int64(byteRate))
	if d < minVoiceMillis*time.Millisecond {
		return voiceWAVInfo{}, errors.New("recording is too short")
	}
	if d > maxVoiceSeconds*time.Second+time.Second {
		return voiceWAVInfo{}, fmt.Errorf("recording is longer than %d minutes", maxVoiceSeconds/60)
	}
	return voiceWAVInfo{duration: d}, nil
}

// stripWrappingCodeFence undoes the one model habit that would visibly break the result: wrapping
// the WHOLE answer in a fence, which turns the whole formatted text into one code block. It only
// unwraps when the fence really is the wrapper — an explicit ```markdown / ```md fence, or a bare
// fence that is the only pair in the answer and sits on the first and last lines. Anything else
// (an answer that merely starts with a code block, a fence with another language tag) is returned
// untouched, because a wrongly-stripped fence would corrupt real content.
func stripWrappingCodeFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return s
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[len(lines)-1]) != "```" {
		return s
	}
	switch strings.ToLower(strings.TrimSpace(strings.TrimPrefix(lines[0], "```"))) {
	case "markdown", "md":
		// An unambiguous wrapper: nobody asks for a markdown document that IS a markdown code
		// block, so inner fences are fine and only the outer pair goes.
	case "":
		fences := 0
		for _, l := range lines {
			if strings.HasPrefix(strings.TrimSpace(l), "```") {
				fences++
			}
		}
		if fences != 2 {
			return s
		}
	default:
		return s
	}
	return strings.Join(lines[1:len(lines)-1], "\n")
}
