package main

import (
	"fmt"

	"example.com/lib"
)

func run(c *lib.Client) error {
	c.Timeout = 5
	return c.Do("/")
}

func main() {
	n := lib.Parse("abc")
	c := &lib.Client{}
	fmt.Println(n, run(c), lib.Version)
}
