package main

import (
	"runtime/debug"
	"time"
)

func worker() { time.Sleep(time.Hour) }

func index(a []int, i int) int { return a[i] }

func main() {
	debug.SetTraceback("all")
	for range 200 {
		go worker()
	}
	time.Sleep(50 * time.Millisecond)
	index(nil, 3)
}
