package streaming

import (
	"context"
	"fmt"

	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
)

func startPCMEncoder(ctx context.Context) (*pcmts.Encoder, error) {
	if err := ctx.Err(); err != nil {
		// Like exec.CommandContext, so a Stop during startup prevents the run.
		return nil, fmt.Errorf("start pcm encoder: %w", err)
	}
	return pcmts.StartEncoder(ctx, nil), nil
}
