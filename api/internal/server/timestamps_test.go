package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/catalystcommunity/firepit/api/internal/csil"
)

// The generated TypeScript decoder refuses a timestamp finer than one
// millisecond, and Postgres stores microseconds.
func TestRouteSendsWholeMilliseconds(t *testing.T) {
	fine := time.Date(2026, 7, 4, 1, 1, 24, 154466123, time.UTC)
	want := time.Date(2026, 7, 4, 1, 1, 24, 154000000, time.UTC)

	handler := route(csil.DecodeEmpty, func(context.Context, csil.Empty) (csil.BoardPage, error) {
		return csil.BoardPage{Boards: []csil.Board{{Slug: "a", Kind: "discussion", CreatedAt: fine, ArchivedAt: &fine}}}, nil
	}, single("BoardPage", csil.EncodeBoardPage))
	payload, err := csil.EncodeEmpty(csil.Empty{})
	require.NoError(t, err)

	page, err := csil.DecodeBoardPage(handler(context.Background(), payload).Payload)
	require.NoError(t, err)
	require.Equal(t, want, page.Boards[0].CreatedAt.UTC())
	require.Equal(t, want, page.Boards[0].ArchivedAt.UTC())
}
