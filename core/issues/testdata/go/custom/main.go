package main

import "fmt"

func open(path string) {
	panic(fmt.Errorf("open %s: %w", path, fmt.Errorf("permission denied")))
}

func main() { open("/data/app.db") }
