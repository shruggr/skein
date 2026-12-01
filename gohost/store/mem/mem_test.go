package mem_test

import (
	"testing"

	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/storetest"
)

var engine = storetest.Engine{New: func(testing.TB) store.Engine { return mem.New(storetest.Node) }}

func TestConformance(t *testing.T) { storetest.Run(t, engine) }

func TestConcurrent(t *testing.T) { storetest.RunConcurrent(t, engine) }
