package admin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/jekabolt/grbpwr-manager/internal/openrouter"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeORCall is what the fake OpenRouter endpoint saw on one call.
type fakeORCall struct {
	System string
	User   string
	// Images — адреса картинок, приехавших в ЭТОМ запросе отдельными content-частями.
	// Пусто у текстового запроса; непусто ровно тогда, когда на провод ушли image_url.
	Images         []string
	ResponseFormat any
}

// orContent разбирает поле `content` ОДНОГО хода, которое на проводе имеет ДВЕ ЗАКОННЫЕ ФОРМЫ:
// строку (текстовый путь) и массив частей (мультимодальный путь, internal/openrouter/multimodal.go).
//
// ⚠ ЭТОТ РАЗБОР ЗАМЕНИЛ `Content string`, И ЭТО БЫЛА НЕ КОСМЕТИКА. Строгий тип давал `json:
// cannot unmarshal array into Go struct field .messages.content of type string` — то есть КРАСНОТУ
// ОТ СЛОМАННОГО СТУБА в тестах, которые про мультимодальность ничего не спрашивают (черновик идеи
// ходит через тот же эндпоинт). Такая краснота не доказывает ничего о поведении и маскирует
// настоящие провалы: она приходит из стенда, а не из кода под замером.
func orContent(t *testing.T, raw json.RawMessage) (text string, images []string) {
	t.Helper()
	if len(raw) == 0 {
		return "", nil
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return asString, nil
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	require.NoError(t, json.Unmarshal(raw, &parts),
		"content обязан быть либо строкой, либо массивом частей — третьей формы на проводе нет")
	for _, p := range parts {
		switch {
		case p.ImageURL != nil:
			images = append(images, p.ImageURL.URL)
		case p.Text != "":
			text += p.Text
		}
	}
	return text, images
}

// newFakeOpenRouter stands up a fake chat/completions endpoint and returns a client wired to it
// plus a pointer to the recorded calls. The handler decides the reply, so a test can serve a good
// answer, a 500, or an empty message.
func newFakeOpenRouter(t *testing.T, reply func(w http.ResponseWriter)) (*openrouter.Client, *[]fakeORCall) {
	t.Helper()
	calls := make([]fakeORCall, 0, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var req struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			ResponseFormat any `json:"response_format"`
		}
		require.NoError(t, json.Unmarshal(body, &req))
		call := fakeORCall{ResponseFormat: req.ResponseFormat}
		for _, m := range req.Messages {
			text, images := orContent(t, m.Content)
			switch m.Role {
			case "system":
				call.System = text
			case "user":
				call.User = text
				call.Images = append(call.Images, images...)
			}
		}
		calls = append(calls, call)
		reply(w)
	}))
	t.Cleanup(srv.Close)
	return openrouter.New(openrouter.Config{APIKey: "test-key", BaseURL: srv.URL}), &calls
}

// orReplyWithContent serves one well-formed completion carrying the given assistant message.
func orReplyWithContent(content string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}}},
		})
	}
}

// TestStripWrappingCodeFence pins where unwrapping stops: only a true wrapper is removed, and real
// content that merely begins with a fence is left alone.
func TestStripWrappingCodeFence(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"markdown wrapper": {"```markdown\n# a\n\nb\n```", "# a\n\nb"},
		"md wrapper":       {"```md\n# a\n```", "# a"},
		"bare wrapper":     {"```\n# a\n\nb\n```", "# a\n\nb"},
		"wrapper with inner fence": {
			"```markdown\n# a\n\n```go\nx := 1\n```\n```",
			"# a\n\n```go\nx := 1\n```",
		},
		"lone code block is content": {
			"```\nx := 1\n```\n\nтекст\n\n```\ny := 2\n```",
			"```\nx := 1\n```\n\nтекст\n\n```\ny := 2\n```",
		},
		"tagged block is content": {"```go\nx := 1\n```", "```go\nx := 1\n```"},
		"no fence at all":         {"# a\n\nb", "# a\n\nb"},
		"unclosed fence":          {"```markdown\n# a", "```markdown\n# a"},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, stripWrappingCodeFence(tc.in))
		})
	}
}

// aiReasonOf pulls the ErrorInfo reason out of a status, or "" when the refusal carries none.
func aiReasonOf(t *testing.T, err error) string {
	t.Helper()
	for _, d := range status.Convert(err).Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info.GetReason()
		}
	}
	return ""
}

// TestAIRefusalsCarryAMachineReadableReason — ПОЧЕМУ ЧЕСТНОГО ТЕКСТА ОКАЗАЛОСЬ МАЛО.
//
// Обе неустранимые причины приезжают одним кодом FailedPrecondition, поэтому клиент показывает их
// одинаково — «помощник не подключён». На бете это правда: ключа нет, состояние штатное. НА ПРОДЕ
// КЛЮЧ ЕСТЬ, и снятый с обслуживания слуг выглядит там ровно так же — спокойным штатным
// состоянием, которое никого не побудит разбираться. То есть, убрав ложь из текста, мы заодно
// сделали поломку ТИХОЙ, а сегодняшний случай был плох именно тем, что о поломке никто не знал,
// пока человек не пожаловался.
//
// Канал для машинночитаемой причины существует и уже используется: grpc-gateway проносит
// google.rpc.Status.details в тело JSON, а клиентский requestHandler разбирает их для нарушений
// полей. Здесь в тот же канал кладётся ErrorInfo с разными reason — текст для человека при этом не
// меняется, он уже верен.
func TestAIRefusalsCarryAMachineReadableReason(t *testing.T) {
	const dead = `{"error":{"message":"No endpoints found for anthropic/claude-3.5-sonnet.","code":404}}`
	deadProvider := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(dead))
	}

	t.Run("ключа нет и слуг мёртв — РАЗНЫЕ reason", func(t *testing.T) {
		_, noKey := (&Server{}).EnhanceText(adminCtx("alice"), noteImprove("текст"))
		require.Equal(t, codes.FailedPrecondition, status.Code(noKey))
		require.Equal(t, aiReasonNotConfigured, aiReasonOf(t, noKey))

		client, _ := newFakeOpenRouter(t, deadProvider)
		_, deadModel := newEnhanceServer(t, client).EnhanceText(adminCtx("alice"), noteImprove("текст"))
		require.Equal(t, codes.FailedPrecondition, status.Code(deadModel))
		require.Equal(t, aiReasonModelUnavailable, aiReasonOf(t, deadModel))

		require.NotEqual(t, aiReasonOf(t, noKey), aiReasonOf(t, deadModel),
			"один reason на обе причины вернул бы ровно ту неразличимость, ради которой всё это")
	})

	t.Run("другие потребители того же клиента — тот же reason", func(t *testing.T) {
		// Клиент один на всех, и различать причину на одном экране, оставив остальные слепыми,
		// значило бы повторить ту же историю на следующей кнопке.
		client, _ := newFakeOpenRouter(t, deadProvider)
		_, enhanceErr := newEnhanceServer(t, client).EnhanceText(adminCtx("alice"), noteImprove("текст"))
		require.Equal(t, aiReasonModelUnavailable, aiReasonOf(t, enhanceErr))

		campErr := campaignTranslateError(
			fmt.Errorf("translate en→fr: %w", openrouter.ErrModelUnavailable), "m/x")
		require.Equal(t, aiReasonModelUnavailable, aiReasonOf(t, campErr))
	})

	t.Run("отказ, который к помощнику не относится, reason НЕ несёт", func(t *testing.T) {
		// errCampaignNotDraft — тоже FailedPrecondition, но это состояние кампании, а не настройка
		// модели. Приклеенный сюда AI-reason увёл бы клиента в «настройка сломана» на совершенно
		// исправном контуре.
		require.Empty(t, aiReasonOf(t, campaignTranslateError(errCampaignNotDraft, "m/x")))
	})

	t.Run("на проводе это доезжает как details с @type", func(t *testing.T) {
		// Форма, которую увидит клиент: grpc-gateway маршалит именно status.Proto() через
		// protojson. Пин на неё стоит здесь, чтобы клиентская проба разбирала настоящую форму,
		// а не выдуманную.
		client, _ := newFakeOpenRouter(t, deadProvider)
		_, err := newEnhanceServer(t, client).EnhanceText(adminCtx("alice"), noteImprove("текст"))
		wire, mErr := protojson.Marshal(status.Convert(err).Proto())
		require.NoError(t, mErr)
		var got struct {
			Code    int `json:"code"`
			Details []struct {
				Type     string            `json:"@type"`
				Reason   string            `json:"reason"`
				Domain   string            `json:"domain"`
				Metadata map[string]string `json:"metadata"`
			} `json:"details"`
		}
		require.NoError(t, json.Unmarshal(wire, &got))
		require.Equal(t, int(codes.FailedPrecondition), got.Code)
		require.Len(t, got.Details, 1)
		require.Equal(t, "type.googleapis.com/google.rpc.ErrorInfo", got.Details[0].Type)
		require.Equal(t, aiReasonModelUnavailable, got.Details[0].Reason)
		require.Equal(t, aiErrorDomain, got.Details[0].Domain)
		require.NotEmpty(t, got.Details[0].Metadata["model"], "слуг машинночитаемо, а не только во фразе")
	})
}
