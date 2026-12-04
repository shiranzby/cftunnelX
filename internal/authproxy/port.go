package authproxy

import (
	"fmt"
	"net"
	"strconv"
)

// FindAvailableListener 从 startPort 开始探测，返回第一个可用的 listener
// 直接返回 listener 而非端口号，避免 TOCTOU 竞态
func FindAvailableListener(startPort int) (net.Listener, error) {
	if startPort < 1 {
		startPort = 1
	}
	endPort := startPort + 100
	if endPort > 65536 {
		endPort = 65536
	}
	if startPort > 65535 {
		return nil, fmt.Errorf("起始端口 %d 超出有效范围 (1-65535)", startPort)
	}
	for p := startPort; p < endPort; p++ {
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err == nil {
			return ln, nil
		}
	}
	return nil, fmt.Errorf("在 %d-%d 范围内未找到可用端口", startPort, endPort-1)
}
