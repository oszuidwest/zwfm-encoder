package coreaudio

import (
	"testing"
	"unsafe"
)

// TestStructLayoutsMatchSDK expects sizeof and offsetof as C compiled against
// the macOS SDK prints them.
func TestStructLayoutsMatchSDK(t *testing.T) {
	t.Parallel()
	var asbd audioStreamBasicDescription
	var buf audioQueueBuffer
	var addr audioObjectPropertyAddress
	var ab audioBuffer
	tests := []struct {
		name      string
		got, want uintptr
	}{
		{"sizeof AudioStreamBasicDescription", unsafe.Sizeof(asbd), 40},
		{"ASBD.mSampleRate", unsafe.Offsetof(asbd.SampleRate), 0},
		{"ASBD.mFormatID", unsafe.Offsetof(asbd.FormatID), 8},
		{"ASBD.mFormatFlags", unsafe.Offsetof(asbd.FormatFlags), 12},
		{"ASBD.mBytesPerPacket", unsafe.Offsetof(asbd.BytesPerPacket), 16},
		{"ASBD.mFramesPerPacket", unsafe.Offsetof(asbd.FramesPerPacket), 20},
		{"ASBD.mBytesPerFrame", unsafe.Offsetof(asbd.BytesPerFrame), 24},
		{"ASBD.mChannelsPerFrame", unsafe.Offsetof(asbd.ChannelsPerFrame), 28},
		{"ASBD.mBitsPerChannel", unsafe.Offsetof(asbd.BitsPerChannel), 32},
		{"ASBD.mReserved", unsafe.Offsetof(asbd.Reserved), 36},
		{"sizeof AudioQueueBuffer", unsafe.Sizeof(buf), 56},
		{"AudioQueueBuffer.mAudioDataBytesCapacity", unsafe.Offsetof(buf.AudioDataBytesCapacity), 0},
		{"AudioQueueBuffer.mAudioData", unsafe.Offsetof(buf.AudioData), 8},
		{"AudioQueueBuffer.mAudioDataByteSize", unsafe.Offsetof(buf.AudioDataByteSize), 16},
		{"AudioQueueBuffer.mUserData", unsafe.Offsetof(buf.UserData), 24},
		{"AudioQueueBuffer.mPacketDescriptionCapacity", unsafe.Offsetof(buf.PacketDescriptionCapacity), 32},
		{"AudioQueueBuffer.mPacketDescriptions", unsafe.Offsetof(buf.PacketDescriptions), 40},
		{"AudioQueueBuffer.mPacketDescriptionCount", unsafe.Offsetof(buf.PacketDescriptionCount), 48},
		{"sizeof AudioObjectPropertyAddress", unsafe.Sizeof(addr), 12},
		{"AudioObjectPropertyAddress.mScope", unsafe.Offsetof(addr.Scope), 4},
		{"AudioObjectPropertyAddress.mElement", unsafe.Offsetof(addr.Element), 8},
		{"sizeof AudioBuffer", unsafe.Sizeof(ab), 16},
		{"AudioBuffer.mDataByteSize", unsafe.Offsetof(ab.DataByteSize), 4},
		{"AudioBuffer.mData", unsafe.Offsetof(ab.Data), 8},
		{"AudioBufferList.mBuffers", audioBufferListHeader, 8},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %d, want %d", tt.name, tt.got, tt.want)
		}
	}
}
