package terra

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func lunaArtifactName(goos, arch string) (string, bool) {
	if arch != "amd64" && arch != "arm64" {
		return "", false
	}
	name := "mcpc-luna-" + goos + "-" + arch
	switch goos {
	case "windows":
		return name + ".exe", true
	case "linux", "darwin":
		return name, true
	default:
		return "", false
	}
}

// The status page only checks availability. Before dispatch, verify the actual
// packaged bytes and pin this digest for the device to check after download.
func (s *Server) lunaArtifact(goos, arch string, verify bool) (string, error) {
	name, ok := lunaArtifactName(goos, arch)
	if !ok {
		return "", errors.New("此平台没有可用的 Luna 更新包。")
	}
	path := filepath.Join(s.cfg.LunaArtifactsDir, name)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", errors.New("Terra 缺少此设备对应的 Luna 更新包。")
	}
	digest, err := lunaManifestDigest(s.cfg.LunaArtifactsDir, name)
	if err != nil || !verify {
		return digest, err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("无法读取 Luna 更新包。")
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", errors.New("读取 Luna 更新包失败。")
	}
	if hex.EncodeToString(hasher.Sum(nil)) != digest {
		return "", errors.New("Luna 更新包的 SHA-256 与 SHA256SUMS 不符。")
	}
	return digest, nil
}

func lunaManifestDigest(dir, name string) (string, error) {
	const limit = 64 << 10
	path := filepath.Join(dir, "SHA256SUMS")
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return "", errors.New("Terra 缺少有效的 Luna 校验清单 SHA256SUMS。")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("无法读取 Luna 校验清单 SHA256SUMS。")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(data) > limit {
		return "", errors.New("无法读取有效的 Luna 校验清单 SHA256SUMS。")
	}
	var digest string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return "", errors.New("Luna 校验清单 SHA256SUMS 格式错误。")
		}
		if strings.TrimPrefix(fields[1], "*") != name {
			continue
		}
		raw, err := hex.DecodeString(fields[0])
		if err != nil || len(raw) != sha256.Size || digest != "" {
			return "", errors.New("Luna 更新包的 SHA-256 条目无效或重复。")
		}
		digest = strings.ToLower(fields[0])
	}
	if digest == "" {
		return "", errors.New("SHA256SUMS 中缺少此 Luna 更新包的校验值。")
	}
	return digest, nil
}
