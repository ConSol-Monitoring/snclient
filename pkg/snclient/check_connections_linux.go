package snclient

import (
	"bufio"
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/consol-monitoring/snclient/pkg/convert"
)

func (l *CheckConnections) addIPV4(ctx context.Context, check *CheckData) error {
	counter, err := l.getProcStats(ctx, check, "/proc/net/tcp")
	if err != nil {
		return err
	}
	l.addEntry("ipv4", check, counter)

	return nil
}

func (l *CheckConnections) addIPV6(ctx context.Context, check *CheckData) error {
	counter, err := l.getProcStats(ctx, check, "/proc/net/tcp6")
	if err != nil {
		return err
	}
	l.addEntry("ipv6", check, counter)

	return nil
}

func (l *CheckConnections) getProcStats(ctx context.Context, check *CheckData, file string) ([]uint64, error) {
	log.Debugf("collecting stats from %s", file)
	procFile, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("open %s: %s", file, err.Error())
	}
	defer procFile.Close()

	counter := make([]uint64, tcpStateMAX)
	fileScanner := bufio.NewScanner(procFile)
	fileScanner.Scan() // skip first header line
	for fileScanner.Scan() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("scan %s canceled: %w", file, ctxErr)
		}
		line := fileScanner.Text()
		fields := strings.Fields(line)
		if len(fields) < 6 {
			log.Debugf("corrupt tcp line: %s", line)

			continue
		}
		state64, err := strconv.ParseInt(fields[3], 16, 32)
		if err != nil {
			log.Debugf("cannot parse tcp state %s: %s", fields[3], err.Error())

			continue
		}
		state := int(state64)
		if state >= len(counter) || state <= 0 {
			log.Debugf("unknown tcp state %s", fields[3])

			continue
		}

		fromA, fromP := l.parseHexIP(fields[1])
		toA, toP := l.parseHexIP(fields[2])
		if !l.matchPorts(check, fromP, toP) {
			continue
		}

		counter[0]++
		counter[state]++

		if log.IsV(LogVerbosityTrace2) {
			// debug full entry
			s := tcpStates(convert.UInt16(state))
			log.Tracef("from: %30s:%-7d to: %30s:%-7d uid: %6s state: %s", fromA, fromP, toA, toP, fields[5], s.String())
		}
	}

	if err := fileScanner.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %s", file, err.Error())
	}

	return counter, nil
}

func (l *CheckConnections) parseHexIP(raw string) (address string, port uint64) {
	fields := strings.Split(raw, ":")
	if len(fields) != 2 {
		return raw, 0
	}

	port, err := strconv.ParseUint(fields[1], 16, 16)
	if err != nil {
		log.Tracef("port parse error for address %s: %s", raw, err.Error())

		return raw, 0
	}

	ipBytes, err := hex.DecodeString(fields[0])
	if err != nil {
		log.Tracef("ip parse error for address %s: %s", raw, err.Error())

		return raw, 0
	}

	// Reverse bytes because the IP is stored in little-endian
	for i, j := 0, len(ipBytes)-1; i < j; i, j = i+1, j-1 {
		ipBytes[i], ipBytes[j] = ipBytes[j], ipBytes[i]
	}

	// Convert to an IP address
	ip := net.IP(ipBytes)

	return ip.String(), port
}
