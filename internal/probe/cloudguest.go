package probe

import (
	"errors"
	"io/fs"
	"strings"
	"unicode/utf8"
)

const (
	FactCloudProvider       = "cloud.provider"
	FactCloudDMIProductName = "cloud.dmi.product_name"
	FactCloudDMISysVendor   = "cloud.dmi.sys_vendor"
	FactCloudDMIBoardVendor = "cloud.dmi.board_vendor"

	CloudProviderGCP     = "gcp"
	CloudProviderAWS     = "aws"
	CloudProviderNone    = "none"
	CloudProviderUnknown = "unknown"

	dmiProductNamePath = "/sys/class/dmi/id/product_name"
	dmiSysVendorPath   = "/sys/class/dmi/id/sys_vendor"
	dmiBoardVendorPath = "/sys/class/dmi/id/board_vendor"
	maxDMILen          = 128
)

func readDMIField(src Source, path string) (string, bool, bool) {
	b, err := src.ReadFile(path)
	if err != nil {
		return "", false, !errors.Is(err, fs.ErrNotExist)
	}
	s := strings.ReplaceAll(string(b), "\x00", "")
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	for len(s) > maxDMILen {
		_, size := utf8.DecodeLastRuneInString(s)
		if size <= 0 {
			s = s[:len(s)-1]
		} else {
			s = s[:len(s)-size]
		}
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false, false
	}
	return s, true, false
}

func isGCPDMI(productName, sysVendor, boardVendor string) bool {
	if strings.EqualFold(productName, "Google Compute Engine") {
		return true
	}
	if strings.EqualFold(sysVendor, "Google") || strings.EqualFold(sysVendor, "Google Compute Engine") {
		return true
	}
	if strings.EqualFold(boardVendor, "Google") || strings.EqualFold(boardVendor, "Google Compute Engine") {
		return true
	}
	return false
}

func isAWSDMI(productName, sysVendor, boardVendor string) bool {
	return strings.EqualFold(productName, "Amazon EC2") ||
		strings.EqualFold(sysVendor, "Amazon EC2") ||
		strings.EqualFold(boardVendor, "Amazon EC2")
}

func collectCloudGuest(src Source, facts map[string]string) {
	if facts == nil {
		return
	}
	prodName, prodOK, prodErr := readDMIField(src, dmiProductNamePath)
	sysVendor, sysOK, sysErr := readDMIField(src, dmiSysVendorPath)
	boardVendor, boardOK, boardErr := readDMIField(src, dmiBoardVendorPath)

	if prodOK {
		facts[FactCloudDMIProductName] = prodName
	}
	if sysOK {
		facts[FactCloudDMISysVendor] = sysVendor
	}
	if boardOK {
		facts[FactCloudDMIBoardVendor] = boardVendor
	}

	anyReadable := prodOK || sysOK || boardOK
	anyReadErr := prodErr || sysErr || boardErr
	gcp := isGCPDMI(prodName, sysVendor, boardVendor)
	aws := isAWSDMI(prodName, sysVendor, boardVendor)

	switch {
	case anyReadErr:
		facts[FactCloudProvider] = CloudProviderUnknown
	case gcp && aws:
		facts[FactCloudProvider] = CloudProviderUnknown
	case gcp:
		facts[FactCloudProvider] = CloudProviderGCP
	case aws:
		facts[FactCloudProvider] = CloudProviderAWS
	case !anyReadable:
		facts[FactCloudProvider] = CloudProviderUnknown
	default:
		facts[FactCloudProvider] = CloudProviderNone
	}
}
