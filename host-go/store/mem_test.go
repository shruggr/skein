package store_test

import (
	"testing"

	"github.com/shruggr/skein/host-go/store/storetest"
)

func TestMemConformance(t *testing.T) {
	storetest.Run(t, storetest.Engine{Spec: func(testing.TB) string { return "mem:" }})
}
