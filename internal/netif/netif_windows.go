package netif

import (
	"math"
	"net"

	"golang.org/x/sys/windows"
)

func speed(i net.Interface) (Speed, error) {
	row := windows.MibIfRow2{InterfaceIndex: uint32(i.Index)}
	if err := windows.GetIfEntry2Ex(windows.MibIfEntryNormal, &row); err != nil {
		return Speed{}, err
	}
	if row.Type == windows.IF_TYPE_IEEE80211 {
		return Speed{WiFi: true}, nil
	}
	if row.TransmitLinkSpeed == math.MaxUint64 { // unknown
		return Speed{}, nil
	}
	return Speed{Mbit: int(row.TransmitLinkSpeed / 1e6)}, nil
}
