package recording

import (
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// localOnDemandRecorder uses MP3 so tests control the fake FFmpeg.
func localOnDemandRecorder(t *testing.T, id string) *types.Recorder {
	t.Helper()
	return &types.Recorder{
		ID:            id,
		Name:          id,
		FilePrefix:    id,
		Enabled:       true,
		Codec:         types.CodecMP3,
		RecordingMode: types.RecordingOnDemand,
		StorageMode:   types.StorageLocal,
		LocalPath:     t.TempDir(),
	}
}
