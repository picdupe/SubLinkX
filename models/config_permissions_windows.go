//go:build windows

package models

import (
	"encoding/base64"
	"fmt"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
)

const windowsSIDPrefix = "S-1-"

const (
	windowsLocalSystemSID    = "S-1-5-18"
	windowsAdministratorsSID = "S-1-5-32-544"
)

func restrictConfigDirectory(path string) error {
	return restrictWindowsPath(path, true)
}

func restrictConfigFile(path string) error {
	return restrictWindowsPath(path, false)
}

func restrictWindowsPath(path string, directory bool) error {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve config path: %w", err)
	}
	ownerSID, err := currentUserSID()
	if err != nil {
		return err
	}
	aceFlags := ""
	if directory {
		aceFlags = "OICI"
	}
	sddl := fmt.Sprintf("O:%sD:P(A;%s;FA;;;%s)(A;%s;FA;;;%s)(A;%s;FA;;;%s)",
		ownerSID, aceFlags, ownerSID, aceFlags, windowsLocalSystemSID, aceFlags, windowsAdministratorsSID)
	script := fmt.Sprintf("$ErrorActionPreference = 'Stop'\n"+
		"if (-not ('SubLinkXNativeAcl' -as [type])) {\n"+
		"Add-Type -TypeDefinition @'\n"+
		"using System;\n"+
		"using System.Runtime.InteropServices;\n"+
		"public static class SubLinkXNativeAcl {\n"+
		"  [DllImport(\"advapi32.dll\", CharSet=CharSet.Unicode, SetLastError=true)] public static extern bool ConvertStringSecurityDescriptorToSecurityDescriptor(string sddl, uint revision, out IntPtr descriptor, out uint size);\n"+
		"  [DllImport(\"advapi32.dll\", CharSet=CharSet.Unicode, SetLastError=true)] public static extern bool SetFileSecurity(string path, uint information, IntPtr descriptor);\n"+
		"  [DllImport(\"kernel32.dll\")] public static extern IntPtr LocalFree(IntPtr memory);\n"+
		"}\n"+
		"'@\n"+
		"}\n"+
		"$path = '%s'\n"+
		"$sddl = '%s'\n"+
		"$descriptor = [IntPtr]::Zero\n"+
		"$size = [uint32]0\n"+
		"if (-not [SubLinkXNativeAcl]::ConvertStringSecurityDescriptorToSecurityDescriptor($sddl, 1, [ref]$descriptor, [ref]$size)) { throw [ComponentModel.Win32Exception]::new([Runtime.InteropServices.Marshal]::GetLastWin32Error()) }\n"+
		"try { if (-not [SubLinkXNativeAcl]::SetFileSecurity($path, 5, $descriptor)) { throw [ComponentModel.Win32Exception]::new([Runtime.InteropServices.Marshal]::GetLastWin32Error()) } } finally { [void][SubLinkXNativeAcl]::LocalFree($descriptor) }\n",
		strings.ReplaceAll(absolutePath, "'", "''"), sddl)
	encoded := base64.StdEncoding.EncodeToString(utf16LE(script))
	output, err := exec.Command("powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", encoded).CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(output))
		if detail == "" {
			detail = "PowerShell returned no diagnostic output"
		}
		return fmt.Errorf("set Windows config ACL: %w: %s", err, detail)
	}
	return nil
}

func currentUserSID() (string, error) {
	current, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("get current Windows user: %w", err)
	}
	if !strings.HasPrefix(current.Uid, windowsSIDPrefix) {
		return "", fmt.Errorf("current Windows user has an invalid SID")
	}
	for _, char := range current.Uid {
		if (char < '0' || char > '9') && char != 'S' && char != '-' {
			return "", fmt.Errorf("current Windows user has an invalid SID")
		}
	}
	return current.Uid, nil
}

func utf16LE(value string) []byte {
	runes := []rune(value)
	encoded := make([]byte, len(runes)*2)
	for i, char := range runes {
		encoded[i*2] = byte(char)
		encoded[i*2+1] = byte(char >> 8)
	}
	return encoded
}
