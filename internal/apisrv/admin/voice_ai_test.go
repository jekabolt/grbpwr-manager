package admin

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/openrouter"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// testWAV builds a 16 kHz mono 16-bit PCM WAV of the given length in milliseconds (silence).
func testWAV(ms int) []byte {
	const rate = 16000
	data := rate * 2 * ms / 1000
	b := make([]byte, 44+data)
	copy(b[0:], "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+data))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1)
	binary.LittleEndian.PutUint16(b[22:], 1)
	binary.LittleEndian.PutUint32(b[24:], rate)
	binary.LittleEndian.PutUint32(b[28:], rate*2)
	binary.LittleEndian.PutUint16(b[32:], 2)
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(data))
	return b
}

func newVoiceServer(client *openrouter.Client) *Server {
	return &Server{ai: newTestRouter(client), voiceSem: make(chan struct{}, maxConcurrentVoice)}
}

func TestParseVoiceWAV(t *testing.T) {
	info, err := parseVoiceWAV(testWAV(2000))
	require.NoError(t, err)
	require.Equal(t, int64(2000), info.duration.Milliseconds())

	_, err = parseVoiceWAV(testWAV(maxVoiceSeconds * 1000))
	require.NoError(t, err, "exactly the cap is allowed")

	for name, b := range map[string][]byte{
		"empty":     nil,
		"not wav":   []byte("OggS this is not a wav file at all"),
		"too short": testWAV(200),
		"too long":  testWAV((maxVoiceSeconds + 5) * 1000),
		"too big":   make([]byte, maxVoiceBytes+1),
	} {
		_, err := parseVoiceWAV(b)
		require.Error(t, err, name)
	}

	eight := testWAV(1000)
	binary.LittleEndian.PutUint16(eight[34:], 8)
	_, err = parseVoiceWAV(eight)
	require.Error(t, err, "8-bit is refused")

	// A second fmt (or data) chunk is ambiguous: refused, whatever the first one said.
	dup := testWAV(1000)
	extra := append([]byte{}, dup[12:36]...) // the fmt chunk again
	dup = append(append(append([]byte{}, dup[:36]...), extra...), dup[36:]...)
	_, err = parseVoiceWAV(dup)
	require.Error(t, err, "duplicate fmt")
	dd := testWAV(1000)
	dd = append(dd, dd[36:]...)
	_, err = parseVoiceWAV(dd)
	require.Error(t, err, "duplicate data")

	// A header written before the length was known (data size 0xFFFFFFFF) reads what is there.
	open := testWAV(1000)
	binary.LittleEndian.PutUint32(open[40:], 0xFFFFFFFF)
	info, err = parseVoiceWAV(open)
	require.NoError(t, err)
	require.Equal(t, int64(1000), info.duration.Milliseconds())
}

func TestParseVoiceAnswer(t *testing.T) {
	raw, md, err := parseVoiceAnswer("```json\n{\"raw\":\"купить коробки s, m.\",\"markdown\":\"- коробки s\\n- коробки m\"}\n```")
	require.NoError(t, err)
	require.Equal(t, "купить коробки s, m.", raw)
	require.Equal(t, "- коробки s\n- коробки m", md)

	raw, md, err = parseVoiceAnswer(`{"raw":"одно предложение."}`)
	require.NoError(t, err)
	require.Equal(t, raw, md, "missing markdown falls back to raw")

	_, _, err = parseVoiceAnswer("sorry, I cannot")
	require.Error(t, err)
}

func TestTranscribeVoiceNotConfigured(t *testing.T) {
	for name, s := range map[string]*Server{
		"nil client":     {},
		"client, no key": {ai: newTestRouter(openrouter.New(openrouter.Config{}))},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := s.TranscribeVoice(signedIn(context.Background()), &pb_admin.TranscribeVoiceRequest{Audio: testWAV(1000)})
			require.Nil(t, resp)
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			require.Equal(t, voiceNotConfiguredMsg, status.Convert(err).Message())
		})
	}
}

func TestTranscribeVoiceRefusesBadAudioBeforeTheCall(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer srv.Close()
	s := newVoiceServer(openrouter.New(openrouter.Config{APIKey: "test-key", BaseURL: srv.URL}))
	_, err := s.TranscribeVoice(signedIn(context.Background()), &pb_admin.TranscribeVoiceRequest{Audio: []byte("nope")})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.False(t, called)
}

// TestTranscribeVoiceSendsAudioPart pins the wire: one text part then one input_audio part carrying
// the very bytes of the recording as base64 wav, JSON mode on; the answer comes back split.
func TestTranscribeVoiceSendsAudioPart(t *testing.T) {
	wav := testWAV(1500)
	var seen struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		ResponseFormat map[string]any `json:"response_format"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		require.NoError(t, json.Unmarshal(body, &seen))
		orReplyWithContent(`{"raw":"нужно купить: коробки, ленты.","markdown":"нужно купить:\n\n- коробки\n- ленты"}`)(w)
	}))
	defer srv.Close()
	s := newVoiceServer(openrouter.New(openrouter.Config{APIKey: "test-key", BaseURL: srv.URL}))

	resp, err := s.TranscribeVoice(signedIn(context.Background()), &pb_admin.TranscribeVoiceRequest{Audio: wav})
	require.NoError(t, err)
	require.Equal(t, "нужно купить: коробки, ленты.", resp.GetRaw())
	require.Equal(t, "нужно купить:\n\n- коробки\n- ленты", resp.GetMarkdown())

	require.Equal(t, "json_object", seen.ResponseFormat["type"])
	var parts []struct {
		Type       string `json:"type"`
		Text       string `json:"text"`
		InputAudio *struct {
			Data   string `json:"data"`
			Format string `json:"format"`
		} `json:"input_audio"`
	}
	require.Len(t, seen.Messages, 2)
	require.NoError(t, json.Unmarshal(seen.Messages[1].Content, &parts))
	require.Len(t, parts, 2)
	require.Equal(t, "text", parts[0].Type)
	require.Equal(t, "input_audio", parts[1].Type)
	require.Equal(t, "wav", parts[1].InputAudio.Format)
	require.Equal(t, base64.StdEncoding.EncodeToString(wav), parts[1].InputAudio.Data)
}

func TestTranscribeVoiceNothingRecognised(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		orReplyWithContent(`{"raw":"","markdown":""}`)(w)
	}))
	defer srv.Close()
	s := newVoiceServer(openrouter.New(openrouter.Config{APIKey: "test-key", BaseURL: srv.URL}))
	_, err := s.TranscribeVoice(signedIn(context.Background()), &pb_admin.TranscribeVoiceRequest{Audio: testWAV(1000)})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
