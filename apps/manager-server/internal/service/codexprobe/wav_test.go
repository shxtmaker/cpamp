package codexprobe

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"math"
	"strings"
	"testing"
)

func TestGenerateDualToneWAVExactHeaderAndSize(t *testing.T) {
	wav := GenerateDualToneWAV()
	if len(wav) != 16044 {
		t.Fatalf("WAV length = %d, want exact 16044 bytes", len(wav))
	}

	if string(wav[0:4]) != "RIFF" {
		t.Fatalf("RIFF magic = %q, want RIFF", string(wav[0:4]))
	}
	if chunkSize := binary.LittleEndian.Uint32(wav[4:8]); chunkSize != 16036 {
		t.Fatalf("RIFF chunk size = %d, want 16036", chunkSize)
	}
	if string(wav[8:12]) != "WAVE" {
		t.Fatalf("WAVE magic = %q, want WAVE", string(wav[8:12]))
	}
	if string(wav[12:16]) != "fmt " {
		t.Fatalf("fmt chunk id = %q, want 'fmt '", string(wav[12:16]))
	}
	if subchunk1Size := binary.LittleEndian.Uint32(wav[16:20]); subchunk1Size != 16 {
		t.Fatalf("fmt subchunk1Size = %d, want 16", subchunk1Size)
	}
	if audioFmt := binary.LittleEndian.Uint16(wav[20:22]); audioFmt != 1 {
		t.Fatalf("audio format = %d, want 1 (PCM)", audioFmt)
	}
	if channels := binary.LittleEndian.Uint16(wav[22:24]); channels != 1 {
		t.Fatalf("channels = %d, want 1 (mono)", channels)
	}
	if sampleRate := binary.LittleEndian.Uint32(wav[24:28]); sampleRate != 16000 {
		t.Fatalf("sampleRate = %d, want 16000", sampleRate)
	}
	if byteRate := binary.LittleEndian.Uint32(wav[28:32]); byteRate != 32000 {
		t.Fatalf("byteRate = %d, want 32000", byteRate)
	}
	if blockAlign := binary.LittleEndian.Uint16(wav[32:34]); blockAlign != 2 {
		t.Fatalf("blockAlign = %d, want 2", blockAlign)
	}
	if bitsPerSample := binary.LittleEndian.Uint16(wav[34:36]); bitsPerSample != 16 {
		t.Fatalf("bitsPerSample = %d, want 16", bitsPerSample)
	}
	if string(wav[36:40]) != "data" {
		t.Fatalf("data chunk id = %q, want data", string(wav[36:40]))
	}
	if dataSize := binary.LittleEndian.Uint32(wav[40:44]); dataSize != 16000 {
		t.Fatalf("data size = %d, want 16000", dataSize)
	}
}

func TestGenerateDualToneWAVFadeAndSpectrum(t *testing.T) {
	wav := GenerateDualToneWAV()
	samples := make([]int16, WAVTotalSamples)
	for i := 0; i < WAVTotalSamples; i++ {
		off := WAVHeaderBytes + i*2
		samples[i] = int16(binary.LittleEndian.Uint16(wav[off : off+2]))
	}

	// 验证首尾 400 采样点线性淡入淡出：起止采样点必须归零且首尾 RMS 显著低于中段稳态区。
	if samples[0] != 0 {
		t.Fatalf("first sample = %d, want 0 (fade-in start)", samples[0])
	}
	if samples[WAVTotalSamples-1] != 0 {
		t.Fatalf("last sample = %d, want 0 (fade-out end)", samples[WAVTotalSamples-1])
	}

	rms := func(seg []int16) float64 {
		var sum float64
		for _, s := range seg {
			v := float64(s)
			sum += v * v
		}
		return math.Sqrt(sum / float64(len(seg)))
	}

	fadeInRMS := rms(samples[0:WAVFadeSamples])
	steadyFirstRMS := rms(samples[WAVFadeSamples:WAVHalfSamples])
	steadySecondRMS := rms(samples[WAVHalfSamples : WAVTotalSamples-WAVFadeSamples])
	fadeOutRMS := rms(samples[WAVTotalSamples-WAVFadeSamples : WAVTotalSamples])

	if fadeInRMS <= 0 || fadeInRMS >= steadyFirstRMS*0.75 {
		t.Fatalf("unexpected fade-in RMS: fadeIn=%.2f steadyFirst=%.2f", fadeInRMS, steadyFirstRMS)
	}
	if fadeOutRMS <= 0 || fadeOutRMS >= steadySecondRMS*0.75 {
		t.Fatalf("unexpected fade-out RMS: fadeOut=%.2f steadySecond=%.2f", fadeOutRMS, steadySecondRMS)
	}

	// 验证前 0.25s 主频为 440Hz，后 0.25s 主频为 880Hz（单频 DFT 幅值对比）。
	dftMag := func(seg []int16, targetHz float64) float64 {
		var re, im float64
		for i, s := range seg {
			angle := 2.0 * math.Pi * targetHz * float64(i) / float64(WAVSampleRate)
			v := float64(s)
			re += v * math.Cos(angle)
			im -= v * math.Sin(angle)
		}
		return math.Hypot(re, im) / float64(len(seg))
	}

	firstHalf := samples[WAVFadeSamples:WAVHalfSamples]
	mag1At440 := dftMag(firstHalf, 440)
	mag1At880 := dftMag(firstHalf, 880)
	mag1At1200 := dftMag(firstHalf, 1200)
	if mag1At440 < 50*mag1At880 || mag1At440 < 50*mag1At1200 {
		t.Fatalf("first half spectrum unexpected: 440Hz=%.2f 880Hz=%.2f 1200Hz=%.2f", mag1At440, mag1At880, mag1At1200)
	}

	secondHalf := samples[WAVHalfSamples : WAVTotalSamples-WAVFadeSamples]
	mag2At440 := dftMag(secondHalf, 440)
	mag2At880 := dftMag(secondHalf, 880)
	mag2At1200 := dftMag(secondHalf, 1200)
	if mag2At880 < 50*mag2At440 || mag2At880 < 50*mag2At1200 {
		t.Fatalf("second half spectrum unexpected: 440Hz=%.2f 880Hz=%.2f 1200Hz=%.2f", mag2At440, mag2At880, mag2At1200)
	}
}

func TestDualToneWAVDataURIRoundTripAndImmutability(t *testing.T) {
	uri := DualToneWAVDataURI()
	if !strings.HasPrefix(uri, WAVDataURIPrefix) {
		t.Fatalf("data URI missing prefix %q: %.40s", WAVDataURIPrefix, uri)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(uri, WAVDataURIPrefix))
	if err != nil {
		t.Fatalf("base64 decode failed: %v", err)
	}
	fresh := GenerateDualToneWAV()
	if len(raw) != WAVTotalBytes || !bytes.Equal(raw, fresh) {
		t.Fatalf("decoded data URI bytes mismatch: got %d bytes, want %d identical bytes", len(raw), WAVTotalBytes)
	}

	// 修改返回的切片不得影响下次生成结果或已缓存的 Data URI。
	fresh[0] = 'X'
	if !bytes.Equal(raw, GenerateDualToneWAV()) {
		t.Fatalf("GenerateDualToneWAV returned shared mutable backing array")
	}
}
