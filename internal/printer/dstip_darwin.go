//go:build darwin

package printer

import (
	"net"
	"syscall"
)

const ipRecvDstAddr = 7 // Darwin IP_RECVDSTADDR

func enableDstAddr(conn *net.UDPConn) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipRecvDstAddr, 1)
	})
}

func readUDPWithDst(conn *net.UDPConn, buf []byte) (int, *net.UDPAddr, net.IP, error) {
	oob := make([]byte, 128)
	n, oobn, _, remote, err := conn.ReadMsgUDP(buf, oob)
	if err != nil {
		return n, remote, nil, err
	}
	msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return n, remote, nil, nil
	}
	for _, m := range msgs {
		if m.Header.Level == syscall.IPPROTO_IP && m.Header.Type == ipRecvDstAddr && len(m.Data) >= 4 {
			return n, remote, net.IPv4(m.Data[0], m.Data[1], m.Data[2], m.Data[3]), nil
		}
	}
	return n, remote, nil, nil
}
