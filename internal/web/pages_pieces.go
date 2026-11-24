package web

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/Battleroid/hls-hydra/internal/core"
)

// JobPieces is optional on Jobs: a download's piece map (queue.Manager has
// it). Without it the job page shows no Pieces panel and the endpoints
// answer 404.
type JobPieces interface {
	// Pieces is the job's map (ErrNotFound: none, e.g. a single-file
	// download that has not started, or one from before a restart).
	Pieces(ctx context.Context, id string) (*core.PieceMap, error)
	// Piece is one piece in detail.
	Piece(ctx context.Context, id string, track, index int) (*core.PieceInfo, error)
}

// jobPieces is GET /jobs/{id}/pieces and GET /api/v1/jobs/{id}/pieces: the
// whole map, or with ?track=T&piece=N one piece. Deltas follow on the event
// stream as "pieces" events.
func (s *Server) jobPieces(w http.ResponseWriter, r *http.Request) {
	jp, ok := s.d.Jobs.(JobPieces)
	if !ok {
		writeJSON(w, http.StatusNotFound, errBody("This server keeps no piece maps."))
		return
	}
	id := r.PathValue("id")
	q := r.URL.Query()
	if q.Has("piece") {
		track, err1 := strconv.Atoi(q.Get("track"))
		piece, err2 := strconv.Atoi(q.Get("piece"))
		if err1 != nil || err2 != nil || track < 0 || piece < 0 {
			writeJSON(w, http.StatusBadRequest, errBody("track and piece must be numbers from 0."))
			return
		}
		p, err := jp.Piece(r.Context(), id, track, piece)
		if err != nil {
			s.piecesErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, p)
		return
	}
	m, err := jp.Pieces(r.Context(), id)
	if err != nil {
		s.piecesErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) piecesErr(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, core.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody("No piece map for this job."))
		return
	}
	s.apiErr(w, r, err)
}
