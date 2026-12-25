package main

type store struct{ m map[string]int }

func (s *store) put(k string) { s.m[k]++ }

func main() {
	s := &store{}
	s.put("a")
}
