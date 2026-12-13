package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// enableVT turns on escape-code processing for a Windows console (Windows 10+).
func enableVT(f *os.File) bool {
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return false
	}
	return windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
