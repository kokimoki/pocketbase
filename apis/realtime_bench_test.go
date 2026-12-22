package apis_test

import (
	"fmt"
	"testing"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/subscriptions"
	"github.com/pocketbase/pocketbase/tools/types"
)

func BenchmarkRealtimeBroadcastIdleClients(b *testing.B) {
	for _, idleClients := range []int{0, 2500, 10000} {
		b.Run(fmt.Sprintf("clients=%d", idleClients), func(b *testing.B) {
			testApp, _ := tests.NewTestApp()
			defer testApp.Cleanup()

			if _, err := apis.NewRouter(testApp); err != nil {
				b.Fatal(err)
			}

			idleCollection := core.NewBaseCollection("bench_rt_idle_a")
			idleCollection.Fields.Add(&core.TextField{Name: "title"})
			idleCollection.ListRule = types.Pointer("")
			idleCollection.ViewRule = types.Pointer("")
			if err := testApp.Save(idleCollection); err != nil {
				b.Fatal(err)
			}

			broadcastCollection := core.NewBaseCollection("bench_rt_broadcast_b")
			broadcastCollection.Fields.Add(&core.TextField{Name: "title"})
			broadcastCollection.ListRule = types.Pointer("")
			broadcastCollection.ViewRule = types.Pointer("")
			if err := testApp.Save(broadcastCollection); err != nil {
				b.Fatal(err)
			}

			for i := 0; i < idleClients; i++ {
				client := subscriptions.NewDefaultClient()
				client.Subscribe(idleCollection.Name + "/*")
				testApp.SubscriptionsBroker().Register(client)
			}

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				record := core.NewRecord(broadcastCollection)
				record.Set("title", "bench")
				if err := testApp.Save(record); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
