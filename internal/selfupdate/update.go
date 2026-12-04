package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"
)

const (
	repo             = "shiranzby/cftunnelX"
	maxArchiveBytes  = 256 * 1024 * 1024 // 256 MiB
	maxChecksumBytes = 1024 * 1024       // 1 MiB
)

type release struct {
	TagName string `json:"tag_name"`
}

// LatestVersion 查询 GitHub 最新版本
func LatestVersion() (string, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get("https://api.github.com/repos/" + repo + "/releases/latest")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("查询失败: HTTP %d", resp.StatusCode)
	}
	var r release
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", err
	}
	return r.TagName, nil
}

// mirrors 下载镜像（与 daemon / relay 保持一致），最后一项为 GitHub 原始地址。
var mirrors = []string{
	"https://ghfast.top/",
	"https://gh-proxy.com/",
	"https://ghproxy.cn/",
	"",
}

// ParseChecksums parses sha256sum-formatted checksums.txt content into filename -> lower-hex map.
func ParseChecksums(raw string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		hash := strings.ToLower(fields[0])
		if len(hash) != 64 {
			continue
		}
		if _, err := hex.DecodeString(hash); err != nil {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		out[name] = hash
	}
	return out
}

// VerifySHA256 verifies data against an expected hex-encoded SHA-256 digest.
func VerifySHA256(data []byte, expectedHex string) error {
	expected := strings.ToLower(strings.TrimSpace(expectedHex))
	if len(expected) != 64 {
		return fmt.Errorf("无效 SHA-256 摘要长度: %d", len(expected))
	}
	sum := sha256.Sum256(data)
	actual := hex.EncodeToString(sum[:])
	if actual != expected {
		return fmt.Errorf("SHA-256 校验不匹配（期望 %s，实际 %s），已中止更新", expected, actual)
	}
	return nil
}

func isValidExecutableHeader(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	// ELF (\x7fELF), PE (MZ), Mach-O (32/64/fat)
	if bytes.HasPrefix(data, []byte{0x7f, 'E', 'L', 'F'}) ||
		bytes.HasPrefix(data, []byte{'M', 'Z'}) ||
		bytes.HasPrefix(data, []byte{0xfe, 0xed, 0xfa, 0xce}) ||
		bytes.HasPrefix(data, []byte{0xfe, 0xed, 0xfa, 0xcf}) ||
		bytes.HasPrefix(data, []byte{0xce, 0xfa, 0xed, 0xfe}) ||
		bytes.HasPrefix(data, []byte{0xcf, 0xfa, 0xed, 0xfe}) ||
		bytes.HasPrefix(data, []byte{0xca, 0xfe, 0xba, 0xbe}) {
		return true
	}
	return false
}

// fetchChecksums 尝试从官方 GitHub（优先）及镜像获取对应版本的 checksums.txt。
func fetchChecksums(version string) (map[string]string, error) {
	origin := fmt.Sprintf("https://github.com/%s/releases/download/%s/checksums.txt", repo, version)
	client := &http.Client{Timeout: 20 * time.Second}
	// 官方源优先，避免受单一镜像篡改影响
	order := append([]string{""}, mirrors[:len(mirrors)-1]...)
	var lastErr error
	for _, m := range order {
		resp, err := client.Get(m + origin)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxChecksumBytes))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		parsed := ParseChecksums(string(body))
		if len(parsed) > 0 {
			return parsed, nil
		}
		lastErr = fmt.Errorf("checksums.txt 为空或格式无效")
	}
	return nil, lastErr
}

// downloadRelease 依次尝试镜像下载发行包，返回包体字节（如 Release 提供 checksums.txt 则强制校验 SHA-256）。
func downloadRelease(version string) ([]byte, error) {
	ext := "tar.gz"
	if runtime.GOOS == "windows" {
		ext = "zip"
	}
	asset := fmt.Sprintf("cftunnelX_%s_%s.%s", runtime.GOOS, runtime.GOARCH, ext)
	origin := fmt.Sprintf("https://github.com/%s/releases/download/%s/", repo, version)

	var expectedHash string
	if checksums, err := fetchChecksums(version); err == nil {
		expectedHash = checksums[asset]
	}

	client := &http.Client{Timeout: 300 * time.Second}
	var lastErr error
	for _, mirror := range mirrors {
		url := mirror + origin + asset
		src := "GitHub"
		if mirror != "" {
			src = strings.TrimRight(mirror, "/")
		}
		resp, err := client.Get(url)
		if err != nil {
			lastErr = err
			fmt.Printf("  下载源 %s 失败: %v\n", src, err)
			continue
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d from %s", resp.StatusCode, src)
			fmt.Printf("  下载源 %s 返回 HTTP %d\n", src, resp.StatusCode)
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxArchiveBytes+1))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if len(body) > maxArchiveBytes {
			lastErr = fmt.Errorf("发行包大小超过 %d 字节上限", maxArchiveBytes)
			continue
		}
		if expectedHash != "" {
			if err := VerifySHA256(body, expectedHash); err != nil {
				lastErr = err
				fmt.Printf("  下载源 %s 校验失败: %v\n", src, err)
				continue
			}
			fmt.Printf("  SHA-256 校验通过 (%s...)\n", expectedHash[:12])
		}
		fmt.Printf("  已从 %s 下载 %d 字节\n", src, len(body))
		return body, nil
	}
	return nil, fmt.Errorf("所有下载源均失败: %w", lastErr)
}

// Update 下载最新版本替换自身
func Update(version string) error {
	pkg, err := downloadRelease(version)
	if err != nil {
		return fmt.Errorf("下载失败: %w", err)
	}

	var binData []byte
	if runtime.GOOS == "windows" {
		binData, err = extractZip(bytes.NewReader(pkg))
	} else {
		binData, err = extractTarGz(bytes.NewReader(pkg))
	}
	if err != nil {
		return err
	}
	if !isValidExecutableHeader(binData) {
		return fmt.Errorf("解压产物不是有效的可执行二进制文件，已中止替换")
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}

	// Windows 不允许覆盖运行中的 exe，先 rename 旧文件
	tmp := exe + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := f.Write(binData); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	f.Close()
	if runtime.GOOS != "windows" {
		os.Chmod(tmp, 0755)
	}
	if runtime.GOOS == "windows" {
		old := exe + ".old"
		os.Remove(old)
		os.Rename(exe, old)
	}
	return os.Rename(tmp, exe)
}

// extractTarGz 从 tar.gz 中取出可执行文件内容。
// 返回 []byte 而不是流式 reader，避免调用方在读取前底层流已被关闭。
func extractTarGz(r io.Reader) ([]byte, error) {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("解压失败: %w", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("tar.gz 中未找到 cftunnelX")
		}
		if err != nil {
			return nil, fmt.Errorf("解压失败: %w", err)
		}
		if hdr.Name == "cftunnelX" || hdr.Name == "cftunnel" {
			return io.ReadAll(tr)
		}
	}
}

// extractZip 从 zip 中取出可执行文件内容。
//
// 旧实现把 zip 写到临时文件后立刻 defer 删除并关闭，却把依赖该文件句柄的
// reader 返回给调用方；在 Windows 上句柄已失效，导致自更新必然失败。
// 现在在临时文件仍然有效时就把内容读入内存，从根本上消除该生命周期问题。
func extractZip(r io.Reader) ([]byte, error) {
	tmp, err := os.CreateTemp("", "cftunnelX-update-*.zip")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := io.Copy(tmp, r); err != nil {
		return nil, err
	}
	info, err := tmp.Stat()
	if err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(tmp, info.Size())
	if err != nil {
		return nil, fmt.Errorf("解压 zip 失败: %w", err)
	}
	for _, f := range zr.File {
		if f.Name == "cftunnelX.exe" || f.Name == "cftunnel.exe" {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			data, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				return nil, err
			}
			return data, nil
		}
	}
	return nil, fmt.Errorf("zip 中未找到 cftunnelX.exe")
}
