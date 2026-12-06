package recording

import (
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// localOnDemandRecorder records Opus, so the recorder runs the fake FFmpeg
// that tests control; pcmRecorder records PCM in-process.
func localOnDemandRecorder(t *testing.T, id string) *types.Recorder {
	t.Helper()
	return &types.Recorder{
		ID:            id,
		Name:          id,
		FilePrefix:    id,
		Enabled:       true,
		Codec:         types.CodecOpus,
		RecordingMode: types.RecordingOnDemand,
		StorageMode:   types.StorageLocal,
		LocalPath:     t.TempDir(),
	}
}
