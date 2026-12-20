package nodehealth

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"k8s.io/apimachinery/pkg/labels"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// Run reports a baseline and changes in the observed condition policy. It only
// reads Nodes and never requests a repair, even when a node becomes eligible.
func Run(ctx context.Context, client kubernetes.Interface, cluster string, once bool, publish func(Report) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	informer := coreinformers.NewNodeInformer(client, 0, cache.Indexers{})
	changed := make(chan struct{}, 1)
	notify := func(any) {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: notify, UpdateFunc: func(_, current any) { notify(current) }, DeleteFunc: notify,
	}); err != nil {
		return fmt.Errorf("register node watch: %w", err)
	}
	go informer.RunWithContext(ctx)
	syncCtx, stopSync := context.WithTimeout(ctx, 30*time.Second)
	synced := cache.WaitForCacheSync(syncCtx.Done(), informer.HasSynced)
	syncErr := syncCtx.Err()
	stopSync()
	if !synced {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("sync node watch (check node list/watch access): %w", syncErr)
	}
	lister := corelisters.NewNodeLister(informer.GetIndexer())
	var previous Report
	for ctx.Err() == nil {
		nodes, err := lister.List(labels.Everything())
		if err != nil {
			return fmt.Errorf("list observed nodes: %w", err)
		}
		now := time.Now()
		report := evaluate(cluster, nodes, now)
		if !reflect.DeepEqual(report, previous) {
			if err := publish(report); err != nil {
				return err
			}
			previous = report
		}
		if once {
			return nil
		}
		waitForChange(ctx, changed, nextCheck(report, now))
	}
	return nil
}

func nextCheck(report Report, now time.Time) time.Duration {
	// Periodically re-evaluate invalid timestamps and blocked nodes even when
	// the API sends no updates.
	delay := 5 * time.Minute
	for _, node := range report.Nodes {
		for _, condition := range node.Conditions {
			if condition.EligibleAt != nil && condition.EligibleAt.After(now) {
				delay = min(delay, condition.EligibleAt.Sub(now))
			}
		}
	}
	return delay
}

func waitForChange(ctx context.Context, changed <-chan struct{}, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-changed:
	case <-timer.C:
	}
}
