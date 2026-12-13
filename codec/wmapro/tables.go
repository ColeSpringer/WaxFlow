// Package wmapro decodes Windows Media Audio 9 Professional (wFormatTag
// 0x0162) from the WAVEFORMATEX and packets container/asf delivers.
//
// Provenance: WMA Pro has no published bitstream specification, so unlike most
// codecs here the tables in this package are not a restatement of a normative
// document. They are a black-box parameter artifact, extracted mechanically
// from FFmpeg's data file in a dedicated analysis pass. The extraction is
// tablesgen_test.go, which pins the upstream file by SHA-256. No decoder logic
// was taken, and the session that writes the decoder consumes only that
// pass's output. Licensing is recorded in THIRD-PARTY-NOTICES.md.
package wmapro

//go:generate go test -tags wmaprotablesgen -run ^TestGenerateTables$ -count=1
