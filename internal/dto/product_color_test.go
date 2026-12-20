package dto

import (
	"testing"

	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"github.com/stretchr/testify/require"
)

func TestColorwayBodyValidatesTheHexOverride(t *testing.T) {
	tests := []struct {
		name     string
		code     string
		override *string
		wantErr  string
	}{
		// T45: an EMPTY code is no longer refused here — it is the family the server proposes
		// (ResolveColorwayFamily) or, on update, keeps; see TestColorwayBodyAcceptsAnEmptyFamily.
		{name: "invalid override", code: "BLK", override: stringPointer("black"), wantErr: "color_hex_override must be #RRGGBB"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := convertMerchInsertToEntity(&pb_common.ColorwayMerchandisingInsert{
				ColorCode:        tt.code,
				ColorHexOverride: tt.override,
			}, "", testColors)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// A malformed or unknown family is treated as not supplied (dictionaries rework), never refused.
func TestColorwayBodyTreatsABadFamilyAsEmpty(t *testing.T) {
	for _, code := range []string{"BL", "blk", "ZZZ", " BLK", "BLKK"} {
		got, err := convertMerchInsertToEntity(&pb_common.ColorwayMerchandisingInsert{ColorCode: code}, "", testColors)
		require.NoError(t, err, code)
		require.Empty(t, got.ColorCode, code)
		require.Empty(t, got.Color, code)
	}
}

func TestColorwayBodyResolvesDictionaryDisplayAndKeepsOptionalOverride(t *testing.T) {
	got, err := convertMerchInsertToEntity(&pb_common.ColorwayMerchandisingInsert{
		ColorCode:        "BLK",
		ColorHexOverride: stringPointer("#010101"),
	}, "", testColors)
	require.NoError(t, err)
	require.Equal(t, "BLK", got.ColorCode)
	require.Equal(t, "black", got.Color)
	require.True(t, got.ColorHexOverride.Valid)
	require.Equal(t, "#010101", got.ColorHexOverride.String)

	resolved := dictionaryColorToPb(got.ColorCode, testColors)
	require.Equal(t, "BLK", resolved.Code)
	require.Equal(t, "black", resolved.Name)
	require.Equal(t, "#000000", resolved.Hex)
}

func TestFilterConditionsCheckOnlyTheColorCodeShape(t *testing.T) {
	tests := []struct {
		name    string
		codes   []string
		wantErr string
	}{
		{name: "lowercase", codes: []string{"blk"}, wantErr: "must be exactly 3 uppercase characters"},
		{name: "unknown matches nothing, no error", codes: []string{"ZZZ"}},
		{name: "valid", codes: []string{"BLK", "WHT"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ConvertPBCommonFilterConditionsToEntity(&pb_common.FilterConditions{ColorCodes: tt.codes}, testColors)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.codes, got.ColorCodes)
		})
	}
}

func stringPointer(value string) *string { return &value }
