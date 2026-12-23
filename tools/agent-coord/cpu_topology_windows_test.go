package main

import "testing"

func TestWindowsCoreCounts(t *testing.T) {
	var buf []byte
	for i, class := range []byte{0, 2, 0, 2, 1} {
		record := make([]byte, 48+16*(i%2))
		record[4] = byte(len(record))
		record[9] = class
		buf = append(buf, record...)
	}
	assertEq(t, windowsCoreCounts(buf), coreCounts{2, 5})
	assertEq(t, windowsCoreCounts(buf[:len(buf)-1]), coreCounts{})
}
