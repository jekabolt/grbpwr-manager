package task

import (
	"database/sql"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

func TestBaseBoardTicker(t *testing.T) {
	cases := map[string]string{
		"lekalo":                      "LEK",
		"лекало фичи":                 "LEKF",
		"development":                 "DEV",
		"Café design team":            "CAFDT",
		"ёж":                          "EZH",
		"йога":                        "YOG",
		"3d print":                    "B3DP",
		"!!!":                         "BRD",
		"a":                           "A",
		"one two three four five six": "ONETT",
	}
	for name, want := range cases {
		require.Equal(t, want, baseBoardTicker(name), name)
	}
}

func TestDeriveBoardTickerSkipsTaken(t *testing.T) {
	require.Equal(t, "LEK", deriveBoardTicker("lekalo", map[string]bool{}))
	require.Equal(t, "LEK2", deriveBoardTicker("lekalo", map[string]bool{"LEK": true}))
	require.Equal(t, "LEK3", deriveBoardTicker("lekalo", map[string]bool{"LEK": true, "LEK2": true}))
}

func TestParseTickerQuery(t *testing.T) {
	key, n, ok := parseTickerQuery(" lek-67 ")
	require.True(t, ok)
	require.Equal(t, "LEK", key)
	require.Equal(t, 67, n)
	for _, bad := range []string{"67", "LEK", "LEK-", "-67", "LEK 67", "1LEK-2", "LEK-67-1"} {
		_, _, ok := parseTickerQuery(bad)
		require.False(t, ok, bad)
	}
}

func TestFormatTaskTicker(t *testing.T) {
	require.Equal(t, "LEK-67", FormatTaskTicker("LEK", sql.NullInt32{Int32: 67, Valid: true}))
	require.Empty(t, FormatTaskTicker("", sql.NullInt32{Int32: 67, Valid: true}))
	require.Empty(t, FormatTaskTicker("LEK", sql.NullInt32{}))
}

func TestTaskMatchTicker(t *testing.T) {
	task := entity.Task{Id: 5, TaskInsert: entity.TaskInsert{Title: "something"}, BoardNumber: sql.NullInt32{Int32: 67, Valid: true}, Ticker: "LEK-67"}
	require.Equal(t, "ticker", taskMatchForTask(&task, nil, "LEK-67", 0, "lek-67").Field)
	// A board renamed between the page query and the ticker read still matches by number.
	task.Ticker = "OLD-67"
	require.Equal(t, "ticker", taskMatchForTask(&task, nil, "NEW-67", 0, "NEW-67").Field)
	require.Equal(t, "ticker", taskMatchForTask(&task, nil, "67", 67, "67").Field)
	// #67 means the task id only.
	require.Nil(t, taskMatchForTask(&task, nil, "67", 67, "#67"))
}
