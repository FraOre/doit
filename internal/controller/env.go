package controller

import "os"

func getEnviron() []string { return os.Environ() }
