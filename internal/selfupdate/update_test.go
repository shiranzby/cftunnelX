package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

const wantPayload = "CFTUNNELX-BINARY-CONTENT"

// TestExtractTarGz 验证 tar.gz 解包能取到名为 cftunnelX 的条目。
func TestExtractTarGz(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	payload := []byte(wantPayload)
	// 先放一个无关条目，确认只挑目标文件
	if err := tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0644, Size: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("read")); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "cftunnelX", Mode: 0755, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	got, err := extractTarGz(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("extractTarGz 失败: %v", err)
	}
	if string(got) != wantPayload {
		t.Errorf("内容 = %q, 期望 %q", string(got), wantPayload)
	}
}

// TestExtractZip 验证 zip 解包。
//
// 这是 P1 缺陷的回归测试：旧实现把 zip 写入临时文件后立刻 defer 删除并关闭，
// 却把依赖该文件句柄的 reader 返回给调用方；在 Windows 上句柄已失效，
// 导致 `cftunnelX update` 必然失败。现在必须在临时文件有效期内读完内容。
func TestExtractZip(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("cftunnelX.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(wantPayload)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	got, err := extractZip(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("extractZip 失败: %v", err)
	}
	if string(got) != wantPayload {
		t.Errorf("内容 = %q, 期望 %q", string(got), wantPayload)
	}
}

// TestExtractMissing 缺少目标文件时返回错误而不是空内容。
func TestExtractMissing(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "other", Mode: 0644, Size: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := extractTarGz(bytes.NewReader(buf.Bytes())); err == nil {
		t.Error("tar.gz 不含 cftunnelX 时应返回错误")
	}
}

func TestParseAndVerifyChecksums(t *testing.T) {
	payload := []byte("sample-release-archive")
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	raw := "# sha256 checksums\n" +
		hexSum + "  cftunnelX_linux_amd64.tar.gz\n" +
		hexSum + " *./cftunnelX_windows_amd64.zip\n" +
		"invalid-line\n"
	parsed := ParseChecksums(raw)
	if parsed["cftunnelX_linux_amd64.tar.gz"] != hexSum {
		t.Fatalf("未正确解析 linux 校验和: %+v", parsed)
	}
	if parsed["cftunnelX_windows_amd64.zip"] != hexSum {
		t.Fatalf("未正确解析 windows 校验和: %+v", parsed)
	}
	if err := VerifySHA256(payload, hexSum); err != nil {
		t.Fatalf("正确校验和不应报错: %v", err)
	}
	if err := VerifySHA256([]byte("tampered"), hexSum); err == nil {
		t.Fatal("篡改内容必须校验失败")
	}
	if !isValidExecutableHeader([]byte{0x7f, 'E', 'L', 'F', 0x02}) || !isValidExecutableHeader([]byte{'M', 'Z', 0x90, 0x00}) {
		t.Fatal("合法 ELF/PE 魔数应通过校验")
	}
	if isValidExecutableHeader([]byte("<html>error page</html>")) {
		t.Fatal("HTML 页面不应通过可执行文件魔数校验")
	}
}
