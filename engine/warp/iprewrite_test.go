package warp

import "testing"

// makeSynWithMSS 造一个最小的 IPv4/TCP SYN 包，带 MSS 选项。
func makeSynWithMSS(mss uint16, syn bool) []byte {
	pkt := make([]byte, 44) // 20 IP + 20 TCP + 4 option
	pkt[0] = 0x45
	pkt[2], pkt[3] = 0, 44
	pkt[8], pkt[9] = 64, 6 // TTL, TCP
	pkt[12], pkt[13], pkt[14], pkt[15] = 192, 0, 2, 111
	pkt[16], pkt[17], pkt[18], pkt[19] = 1, 1, 1, 1

	tcp := pkt[20:]
	tcp[0], tcp[1] = 0x30, 0x39 // src port
	tcp[2], tcp[3] = 0x01, 0xBB // dst port 443
	tcp[12] = 0x60              // data offset = 6 (24 bytes)
	if syn {
		tcp[13] = 0x02
	} else {
		tcp[13] = 0x10 // ACK
	}
	tcp[20], tcp[21], tcp[22], tcp[23] = 2, 4, byte(mss>>8), byte(mss)

	fixIPv4HeaderChecksum(pkt)
	src := [4]byte{192, 0, 2, 111}
	dst := [4]byte{1, 1, 1, 1}
	fixTCPChecksum(tcp, src, dst)
	return pkt
}

func tcpSumOK(pkt []byte) bool {
	ihl := int(pkt[0]&0x0F) * 4
	total := int(pkt[2])<<8 | int(pkt[3])
	tcp := pkt[ihl:total]
	sum := onesSum(0, []byte{pkt[12], pkt[13], pkt[14], pkt[15]})
	sum = onesSum(sum, []byte{pkt[16], pkt[17], pkt[18], pkt[19]})
	sum += 6 + uint32(len(tcp))
	sum = onesSum(sum, tcp)
	return fold16(sum) == 0xFFFF
}

func TestClampTCPMSS(t *testing.T) {
	pkt := makeSynWithMSS(1460, true)
	if !tcpSumOK(pkt) {
		t.Fatal("构造的 SYN 包校验和就不对")
	}
	if !clampTCPMSS(pkt, 1080) {
		t.Fatal("1460 > 1080 应当被钳制")
	}
	got := uint16(pkt[42])<<8 | uint16(pkt[43])
	if got != 1080 {
		t.Fatalf("MSS 应为 1080，实际 %d", got)
	}
	if !tcpSumOK(pkt) {
		t.Fatal("改 MSS 后 TCP 校验和没有重算对")
	}
	if clampTCPMSS(pkt, 1080) {
		t.Fatal("已经钳到上限不该再改一次")
	}
	// 非 SYN 包不动。
	ack := makeSynWithMSS(1460, false)
	if clampTCPMSS(ack, 1080) {
		t.Fatal("非 SYN 包不应被修改")
	}
	// 分片偏移非 0 的后续片不带 TCP 头，不能改。
	frag := makeSynWithMSS(1460, true)
	frag[7] = 1
	if clampTCPMSS(frag, 1080) {
		t.Fatal("后续分片不应被修改")
	}
}
