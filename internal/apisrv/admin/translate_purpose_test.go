package admin

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jekabolt/grbpwr-manager/internal/aiprov"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
)

// teams-guard lane 3, item 4 — a tech pack's translation is booked as tech-pack translation.

func teamTwo() context.Context {
	return tenant.With(signedIn(context.Background()), tenant.Team{ID: 2, FileKey: "0123456789abcdef0123456789abcdef"})
}

// TestTechPackTranslationSpendsUnderItsOwnPurpose — item 4: a tech pack's press books its row as
// chat.techpack_translate (tech-pack translation), a shop press as chat.email_translate.
// MUTATION (measured): translateFieldsPurposeOf always answering the email purpose → red.
func TestTechPackTranslationSpendsUnderItsOwnPurpose(t *testing.T) {
	answer := `{"translations":{"fr":{"name":"x","description":"y"},"de":{"name":"x","description":"y"}}}`
	for want, c := range map[string]pb_admin.TranslateContext{
		entity.AIPurposeTechPackTranslate: pb_admin.TranslateContext_TRANSLATE_CONTEXT_TECHPACK,
		entity.AIPurposeEmailTranslate:    pb_admin.TranslateContext_TRANSLATE_CONTEXT_UNKNOWN,
	} {
		client, calls := newTranslateOpenRouter(t, answer)
		ai, store := newLedgeredRouter(t, client)
		s := &Server{ai: ai, enhanceSem: make(chan struct{}, maxConcurrentEnhance)}
		req := translateReq()
		req.Context = c
		_, err := s.TranslateFields(teamTwo(), req)
		require.NoError(t, err, want)
		require.Len(t, *calls, 1, want)
		rows := store.Rows()
		require.Len(t, rows, 1, want)
		require.Equal(t, want, rows[0].Start.Purpose)
	}
	info, ok := aiprov.PurposeInfo(entity.AIPurposeTechPackTranslate)
	require.True(t, ok, "the AI providers panel lists the purpose")
	require.Equal(t, "tech-pack translation", info.Label)
}
