// Package codexprobe 实现纯 Go 标准库内存双音 WAV 生成、能力感知主动双探针、
// 解耦 HTTP 失败率的质量确认门禁以及 Wave 1 Lease Outbox 联动处置。
package codexprobe

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"sync"
)

const (
	// WAV 音频参数常量：16kHz 单声道 16-bit signed PCM 小端，时长 0.5s（8000 采样点）。
	WAVSampleRate    = 16000
	WAVChannels      = 1
	WAVBitsPerSample = 16
	WAVTotalSamples  = 8000
	WAVHalfSamples   = 4000
	WAVFadeSamples   = 400

	// 双音频率：前 0.25s 为 440Hz，后 0.25s 为 880Hz。
	WAVFirstToneHz  = 440.0
	WAVSecondToneHz = 880.0

	// 16-bit PCM 峰值比例（留有余量避免削波失真）。
	wavAmplitudeScale = 0.8 * 32767.0

	// 标准 44 字节 RIFF/WAVE 头 + 16,000 字节 PCM 载荷 = 精确 16,044 字节。
	WAVHeaderBytes   = 44
	WAVDataBytes     = WAVTotalSamples * WAVChannels * (WAVBitsPerSample / 8)
	WAVTotalBytes    = WAVHeaderBytes + WAVDataBytes
	WAVDataURIPrefix = "data:audio/wav;base64,"
)

var (
	dualToneDataURIOnce sync.Once
	dualToneDataURIVal  string
)

// GenerateDualToneWAV 使用纯 Go 标准库在内存中动态生成 0.5s 双音 WAV 字节流：
//   - 采样率 16000Hz，单声道，16-bit signed PCM 小端；
//   - 前 0.25s（4000 采样点）440Hz 正弦波，后 0.25s（4000 采样点）880Hz 正弦波；
//   - 前 400 采样点线性淡入，后 400 采样点线性淡出；
//   - 44 字节标准 RIFF/WAVE 头 + 16,000 字节 PCM 数据 = 精确 16,044 字节。
func GenerateDualToneWAV() []byte {
	buf := make([]byte, WAVTotalBytes)

	// RIFF 块头（12 字节）
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+WAVDataBytes))
	copy(buf[8:12], "WAVE")

	// fmt 子块（24 字节，PCM 格式码 = 1）
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], WAVChannels)
	binary.LittleEndian.PutUint32(buf[24:28], WAVSampleRate)
	byteRate := uint32(WAVSampleRate * WAVChannels * (WAVBitsPerSample / 8))
	blockAlign := uint16(WAVChannels * (WAVBitsPerSample / 8))
	binary.LittleEndian.PutUint32(buf[28:32], byteRate)
	binary.LittleEndian.PutUint16(buf[32:34], blockAlign)
	binary.LittleEndian.PutUint16(buf[34:36], WAVBitsPerSample)

	// data 子块头（8 字节）
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(WAVDataBytes))

	// PCM 采样数据（8000 个 int16 小端采样点）
	offset := WAVHeaderBytes
	for i := 0; i < WAVTotalSamples; i++ {
		freq := WAVFirstToneHz
		if i >= WAVHalfSamples {
			freq = WAVSecondToneHz
		}
		t := float64(i) / float64(WAVSampleRate)
		env := 1.0
		if i < WAVFadeSamples {
			env = float64(i) / float64(WAVFadeSamples)
		} else if i >= WAVTotalSamples-WAVFadeSamples {
			env = float64(WAVTotalSamples-1-i) / float64(WAVFadeSamples)
		}

		val := math.Sin(2.0*math.Pi*freq*t) * env * wavAmplitudeScale
		sample := int16(math.Round(val))
		binary.LittleEndian.PutUint16(buf[offset:offset+2], uint16(sample))
		offset += 2
	}

	return buf
}

// DualToneWAVDataURI 返回编码为 data:audio/wav;base64,... 的只读数据 URI。
func DualToneWAVDataURI() string {
	dualToneDataURIOnce.Do(func() {
		wav := GenerateDualToneWAV()
		dualToneDataURIVal = WAVDataURIPrefix + base64.StdEncoding.EncodeToString(wav)
	})
	return dualToneDataURIVal
}
