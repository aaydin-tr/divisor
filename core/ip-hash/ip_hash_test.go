package ip_hash

import (
	"bufio"
	"fmt"
	"strings"
	"testing"

	"github.com/aaydin-tr/divisor/core/pool"
	"github.com/aaydin-tr/divisor/mocks"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/helper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func ipHashConfig(n int) *config.Config {
	cfg := &config.Config{HashFunc: helper.HashFunc}
	for i := 0; i < n; i++ {
		cfg.Backends = append(cfg.Backends, config.Backend{Url: fmt.Sprintf("localhost:%d", 8080+i)})
	}
	return cfg
}

const clientSamples = 256

func clientIP(i int) string { return fmt.Sprintf("10.%d.%d.%d", i%7, i/3, i) }

func TestIPHashIsStablePerClient(t *testing.T) {
	backends := mocks.NewBackends(3)
	ih := New(ipHashConfig(3))
	mocks.JoinAll(ih, backends)

	seen := map[*pool.Backend]int{}
	for i := 0; i < clientSamples; i++ {
		first := ih.Pick(mocks.RequestFrom(clientIP(i)))
		assert.Same(t, first, ih.Pick(mocks.RequestFrom(clientIP(i))), "client %d must map to one Backend", i)
		seen[first]++
	}
	assert.Len(t, seen, 3, "clients spread over every Alive Backend")
}

func picksOf(balancer pool.Balancer) []*pool.Backend {
	picks := make([]*pool.Backend, clientSamples)
	for i := range picks {
		picks[i] = balancer.Pick(mocks.RequestFrom(clientIP(i)))
	}
	return picks
}

func TestIPHashRoutingDoesNotDependOnJoinOrder(t *testing.T) {
	backends := mocks.NewBackends(3)
	inConfigOrder := New(ipHashConfig(3))
	mocks.JoinAll(inConfigOrder, backends)
	shuffled := New(ipHashConfig(3))
	mocks.JoinAll(shuffled, []*pool.Backend{backends[2], backends[0], backends[1]})

	assert.Equal(t, picksOf(inConfigOrder), picksOf(shuffled))
}

// A Reload that changes an entry (its health_check_path, say) Joins a new
// Backend at the same address before the old one Leaves.
func TestIPHashChangedEntryKeepsItsClients(t *testing.T) {
	backends := mocks.NewBackends(3)
	ih := New(ipHashConfig(3))
	mocks.JoinAll(ih, backends)
	before := picksOf(ih)

	changed := mocks.NewBackend(backends[1].Addr)
	ih.Join(changed)
	ih.Leave(backends[1])

	movedToChanged := 0
	for i, picked := range picksOf(ih) {
		if before[i] == backends[1] {
			assert.Same(t, changed, picked, "client %d must follow its Backend's address to the changed entry", i)
			movedToChanged++
			continue
		}
		assert.Same(t, before[i], picked, "client %d of an untouched Backend moved", i)
	}
	assert.NotZero(t, movedToChanged)
}

func TestIPHashNothingAlive(t *testing.T) {
	backends := mocks.NewBackends(2)
	ih := New(ipHashConfig(2))
	assert.Nil(t, ih.Pick(mocks.RequestFrom("10.0.0.1")))

	ih.Join(backends[0])
	ih.Leave(backends[0])
	assert.Nil(t, ih.Pick(mocks.RequestFrom("10.0.0.1")))
}

func TestDuplicateAddressTwinKeepsItsVirtualNodes(t *testing.T) {
	backends := mocks.NewBackends(2)
	backends[1].Addr = backends[0].Addr
	backends[1].AddressOccurrence = 1 // the Pool numbers entries sharing an address
	cfg := ipHashConfig(2)
	cfg.Backends[1].Url = cfg.Backends[0].Url
	ih := New(cfg)
	mocks.JoinAll(ih, backends)

	before := make([]*pool.Backend, clientSamples)
	for i := range before {
		before[i] = ih.Pick(mocks.RequestFrom(clientIP(i)))
	}

	ih.Leave(backends[0])
	for i := 0; i < clientSamples; i++ {
		assert.Same(t, backends[1], ih.Pick(mocks.RequestFrom(clientIP(i))), "client %d must fail over to the twin", i)
	}

	ih.Join(backends[0])
	for i := 0; i < clientSamples; i++ {
		assert.Same(t, before[i], ih.Pick(mocks.RequestFrom(clientIP(i))), "client %d must route as it did before the flap", i)
	}
}

func TestIPHashAddressOccurrenceShiftNeverLeavesTheBackendUnpickable(t *testing.T) {
	backend := mocks.NewBackends(1)[0]
	ih := New(ipHashConfig(1))
	ih.Join(backend)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 500; i++ {
			previousAddressOccurrence := backend.AddressOccurrence
			backend.AddressOccurrence = 1 - previousAddressOccurrence
			ih.(pool.RingBalancer).MoveToNewAddressOccurrences([]pool.AddressOccurrenceShift{{Backend: backend, PreviousAddressOccurrence: previousAddressOccurrence}})
		}
	}()

	ctx := mocks.RequestFrom("10.1.2.3")
	for {
		select {
		case <-done:
			return
		default:
			if ih.Pick(ctx) == nil {
				t.Fatal("the only Alive Backend was off the ring while its AddressOccurrence shifted")
			}
		}
	}
}

// A Reload swapping two entries at one address moves both in one call; the
// Client IPs of that address must not visit another address meanwhile.
func TestIPHashSwappingTwoEntriesAtOneAddressKeepsTheirClientsOnIt(t *testing.T) {
	backends := mocks.NewBackends(3)
	first, second := backends[0], backends[1]
	second.Addr = first.Addr
	second.AddressOccurrence = 1
	ih := New(ipHashConfig(3))
	mocks.JoinAll(ih, backends)
	var clientsOfTheAddress []*fasthttp.RequestCtx
	for i := 0; i < clientSamples; i++ {
		if ctx := mocks.RequestFrom(clientIP(i)); ih.Pick(ctx).Addr == first.Addr {
			clientsOfTheAddress = append(clientsOfTheAddress, ctx)
		}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 500; i++ {
			previousOfFirst, previousOfSecond := first.AddressOccurrence, second.AddressOccurrence
			first.AddressOccurrence, second.AddressOccurrence = previousOfSecond, previousOfFirst
			ih.(pool.RingBalancer).MoveToNewAddressOccurrences([]pool.AddressOccurrenceShift{
				{Backend: second, PreviousAddressOccurrence: previousOfSecond},
				{Backend: first, PreviousAddressOccurrence: previousOfFirst},
			})
		}
	}()

	for {
		select {
		case <-done:
			return
		default:
			for _, ctx := range clientsOfTheAddress {
				if picked := ih.Pick(ctx); picked.Addr != first.Addr {
					t.Fatalf("a Client IP of %s went to %s while its two entries swapped", first.Addr, picked.Addr)
				}
			}
		}
	}
}

// With 100 virtual nodes per Backend the split is close to even; with the old
// len(backends)² count (9 per Backend here) it was lumpy.
func TestIPHashSpreadsClientsEvenly(t *testing.T) {
	const backendCount, clients = 3, 10000
	backends := mocks.NewBackends(backendCount)
	ih := New(ipHashConfig(backendCount))
	mocks.JoinAll(ih, backends)

	share := map[*pool.Backend]int{}
	for i := 0; i < clients; i++ {
		share[ih.Pick(mocks.RequestFrom(fmt.Sprintf("10.%d.%d.%d", (i>>16)&255, (i>>8)&255, i&255)))]++
	}
	ideal := clients / backendCount
	for b, got := range share {
		assert.InDelta(t, ideal, got, float64(ideal)*0.25, "Backend %s share %d is more than 25%% off the ideal %d", b.Addr, got, ideal)
	}
}

// A Reload hands the Balancer Backends it was not constructed with; only the
// clients they take over move.
func TestIPHashBackendAddedAfterConstructionTakesOverSomeClients(t *testing.T) {
	backends := mocks.NewBackends(2)
	ih := New(ipHashConfig(2))
	mocks.JoinAll(ih, backends)
	before := make([]*pool.Backend, clientSamples)
	for i := range before {
		before[i] = ih.Pick(mocks.RequestFrom(clientIP(i)))
	}

	added := mocks.NewBackend("localhost:9000")
	ih.Join(added)

	movedToAdded := 0
	for i := 0; i < clientSamples; i++ {
		picked := ih.Pick(mocks.RequestFrom(clientIP(i)))
		if picked == added {
			movedToAdded++
			continue
		}
		assert.Same(t, before[i], picked, "client %d moved between the Backends that were already there", i)
	}
	assert.NotZero(t, movedToAdded, "the added Backend takes over some clients")

	ih.Leave(added)
	ih.Leave(backends[0])
	for i := 0; i < clientSamples; i++ {
		assert.Same(t, backends[1], ih.Pick(mocks.RequestFrom(clientIP(i))))
	}
}

func ipHashWith(backends ...*pool.Backend) pool.Balancer {
	ih := New(ipHashConfig(len(backends)))
	mocks.JoinAll(ih, backends)
	return ih
}

// A Retry lands where the Client IP stays once the Pool marks the tried Backends Down.
func TestIPHashPickUntriedIsTheBackendTheClientMapsToOnceTheTriedOnesLeave(t *testing.T) {
	backends := mocks.NewBackends(4)
	ih := ipHashWith(backends...)
	withoutEach := map[*pool.Backend]pool.Balancer{}
	for left := range backends {
		remaining := append(append([]*pool.Backend{}, backends[:left]...), backends[left+1:]...)
		withoutEach[backends[left]] = ipHashWith(remaining...)
	}
	withoutTheFirstAndThird := ipHashWith(backends[1], backends[3])

	for i := 0; i < clientSamples; i++ {
		client := mocks.RequestFrom(clientIP(i))
		firstAttempt := ih.Pick(client)
		assert.Same(t, withoutEach[firstAttempt].Pick(client), ih.PickUntried(client, []*pool.Backend{firstAttempt}), "client %d after its own Backend failed", i)
		assert.Same(t, withoutTheFirstAndThird.Pick(client), ih.PickUntried(client, []*pool.Backend{backends[0], backends[2]}), "client %d with two Backends tried", i)
	}
}

func TestIPHashPickUntriedFindsNothingOnceEveryAliveBackendIsTried(t *testing.T) {
	backends := mocks.NewBackends(2)
	ih := New(ipHashConfig(2))
	client := mocks.RequestFrom("10.0.0.1")
	assert.Nil(t, ih.PickUntried(client, nil), "nothing Alive → nil")

	mocks.JoinAll(ih, backends)
	assert.Nil(t, ih.PickUntried(client, backends))
}

const tenantHeader = "X-Tenant-ID"

func ipHashOnTheTenantHeader(backends ...*pool.Backend) pool.Balancer {
	cfg := ipHashConfig(len(backends))
	cfg.IPHash.Header = tenantHeader
	ih := New(cfg)
	mocks.JoinAll(ih, backends)
	return ih
}

// requestFrom parses the request as fasthttp's server does, so header values are trimmed as on the wire.
func requestFrom(t *testing.T, clientIP string, headerLines ...string) *fasthttp.RequestCtx {
	t.Helper()
	ctx := mocks.RequestFrom(clientIP)
	raw := "GET / HTTP/1.1\r\nHost: divisor.example\r\n" + strings.Join(headerLines, "") + "\r\n"
	require.NoError(t, ctx.Request.Read(bufio.NewReader(strings.NewReader(raw))))
	return ctx
}

func tenant(i int) string { return fmt.Sprintf("tenant-%d", i) }

func TestIPHashOnAHeaderSendsEveryRequestOfOneValueToOneBackendWhateverItsClientIP(t *testing.T) {
	ih := ipHashOnTheTenantHeader(mocks.NewBackends(3)...)

	seen := map[*pool.Backend]int{}
	for tenantNumber := 0; tenantNumber < 64; tenantNumber++ {
		tenantLine := tenantHeader + ": " + tenant(tenantNumber) + "\r\n"
		first := ih.Pick(requestFrom(t, clientIP(0), tenantLine))
		for i := 1; i < 16; i++ {
			assert.Same(t, first, ih.Pick(requestFrom(t, clientIP(i), tenantLine)), "%s from client %d", tenant(tenantNumber), i)
		}
		seen[first]++
	}
	assert.Len(t, seen, 3, "header values spread over every Alive Backend")
}

func TestIPHashOnAHeaderHashesItsValueInPlaceOfTheClientIP(t *testing.T) {
	backends := mocks.NewBackends(3)
	onTheHeader, onTheClientIP := ipHashOnTheTenantHeader(backends...), ipHashWith(backends...)

	for i := 0; i < clientSamples; i++ {
		carryingAnAddress := requestFrom(t, "192.0.2.1", tenantHeader+": "+clientIP(i)+"\r\n")
		assert.Same(t, onTheClientIP.Pick(mocks.RequestFrom(clientIP(i))), onTheHeader.Pick(carryingAnAddress), "value %s", clientIP(i))
	}
}

func TestIPHashOnAHeaderFallsBackToTheClientIPWithoutANonEmptyValue(t *testing.T) {
	backends := mocks.NewBackends(3)
	onTheHeader, onTheClientIP := ipHashOnTheTenantHeader(backends...), ipHashWith(backends...)

	for name, headerLines := range map[string][]string{
		"absent":          nil,
		"empty":           {tenantHeader + ":\r\n"},
		"only whitespace": {tenantHeader + ":   \t \r\n"},
		"another header":  {"X-Other: acme\r\n"},
	} {
		for i := 0; i < clientSamples; i++ {
			assert.Same(t, onTheClientIP.Pick(mocks.RequestFrom(clientIP(i))), onTheHeader.Pick(requestFrom(t, clientIP(i), headerLines...)), "%s, client %d", name, i)
		}
	}
}

func TestIPHashOnAHeaderSentTwiceHashesItsFirstLine(t *testing.T) {
	ih := ipHashOnTheTenantHeader(mocks.NewBackends(3)...)

	for i := 0; i < clientSamples; i++ {
		firstLineAlone := ih.Pick(requestFrom(t, clientIP(i), tenantHeader+": "+tenant(i)+"\r\n"))
		twoLines := requestFrom(t, clientIP(i), tenantHeader+": "+tenant(i)+"\r\n", tenantHeader+": "+tenant(i+1)+"\r\n")
		assert.Same(t, firstLineAlone, ih.Pick(twoLines), "%s", tenant(i))
	}
}

// A Retry walks the ring on from the header value's position, as from a Client IP's.
func TestIPHashOnAHeaderPickUntriedIsTheBackendTheValueMapsToOnceTheTriedOneLeaves(t *testing.T) {
	backends := mocks.NewBackends(4)
	ih := ipHashOnTheTenantHeader(backends...)
	withoutEach := map[*pool.Backend]pool.Balancer{}
	for left := range backends {
		withoutEach[backends[left]] = ipHashOnTheTenantHeader(append(append([]*pool.Backend{}, backends[:left]...), backends[left+1:]...)...)
	}

	for i := 0; i < clientSamples; i++ {
		request := requestFrom(t, clientIP(0), tenantHeader+": "+tenant(i)+"\r\n")
		firstAttempt := ih.Pick(request)
		assert.Same(t, withoutEach[firstAttempt].Pick(request), ih.PickUntried(request, []*pool.Backend{firstAttempt}), "%s", tenant(i))
	}
}

func TestIPHashPickUntriedTellsApartBackendsSharingAnAddress(t *testing.T) {
	backends := mocks.NewBackends(2)
	backends[1].Addr = backends[0].Addr
	backends[1].AddressOccurrence = 1
	ih := New(ipHashConfig(2))
	mocks.JoinAll(ih, backends)

	for i := 0; i < clientSamples; i++ {
		client := mocks.RequestFrom(clientIP(i))
		tried := ih.Pick(client)
		twin := backends[0]
		if tried == backends[0] {
			twin = backends[1]
		}
		assert.Same(t, twin, ih.PickUntried(client, []*pool.Backend{tried}), "client %d", i)
	}
}
