//go:build !darwin

package printer

import "net"

func enableDstAddr(conn *net.UDPConn) {}

func readUDPWithDst(conn *net.UDPConn, buf []byte) (int, *net.UDPAddr, net.IP, error) {
	n, remote, err := conn.ReadFromUDP(buf)
	return n, remote, nil, err
}
