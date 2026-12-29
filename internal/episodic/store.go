package episodic

import (
	"context"

	"github.com/scrypster/muninndb/internal/types"
)

// EpisodicStore defines the interface for episodic memory operations.
type EpisodicStore interface {
	// CreateEpisode creates a new open episode.
	CreateEpisode(ctx context.Context, ws [8]byte, title string) (*Episode, error)

	// AppendFrame adds a frame to an episode, atomically incrementing FrameCount.
	AppendFrame(ctx context.Context, ws [8]byte, episodeID types.ULID, engramID types.ULID, note string) (*EpisodeFrame, error)

	// CloseEpisode closes an episode (sets ClosedAt if not already closed).
	CloseEpisode(ctx context.Context, ws [8]byte, episodeID types.ULID) error

	// GetEpisode retrieves an episode by ID.
	GetEpisode(ctx context.Context, ws [8]byte, episodeID types.ULID) (*Episode, error)

	// ListFrames retrieves all frames for an episode in position order.
	ListFrames(ctx context.Context, ws [8]byte, episodeID types.ULID) ([]*EpisodeFrame, error)

	// ListEpisodes retrieves the most recent N episodes for a vault (open or closed).
	ListEpisodes(ctx context.Context, ws [8]byte, limit int) ([]*Episode, error)
}
