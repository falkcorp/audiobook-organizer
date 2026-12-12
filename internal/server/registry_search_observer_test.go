// file: internal/server/registry_search_observer_test.go
// guid: c4e1f0a2-7d3b-4f58-9a61-2b8e5d7c3f90

package server

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/serviceregistry"
)

// Regression for search serving stale titles: NewServer handed the service
// registry the BARE store (Override("store", ...)) and only installed the
// search-indexing decorator on s.store later, in Start. Every registry-built
// service -- audiobooks, metafetch, merge, every plugin op -- captured the bare
// store at Build time, so their UpdateBook calls never re-indexed.
//
// Indexing is now staged by the store itself (F7-09: books' stager marks every
// book a batch writes, in that batch), so there is no wrapper to hold the
// wrong side of: the registry, the server and the global store are one raw
// store, and every write through any of them reaches the index.
//
// These tests build the server through NewServer over books' store on core
// storage with the index open (newLiveServer), switch search live through
// startSearchIndexing, the same method Start calls, then write through the
// store the REGISTRY hands its services.

// isRawStore reports whether s is not a decorator: it exposes no Unwrap, so a
// plain type assertion sees everything the store implements.
func isRawStore(s database.Store) bool {
	_, wrapped := s.(database.StoreUnwrapper)
	return !wrapped
}

func registryStore(t *testing.T, srv *Server) database.Store {
	t.Helper()
	if srv.container == nil {
		t.Fatal("NewServer did not build a service registry container")
	}
	st, ok := serviceregistry.TryGet[database.Store](srv.container, serviceregistry.KeyStore)
	if !ok || st == nil {
		t.Fatal("registry has no store under KeyStore")
	}
	return st
}

func TestRegistryStore_UpdateBookReindexesTitle(t *testing.T) {
	prevGlobal := database.GetGlobalStore()
	t.Cleanup(func() { database.SetGlobalStore(prevGlobal) })
	srv, live := newLiveServer(t)
	regStore := registryStore(t, srv)

	// The registry, the server and (after Start) the global store must be one
	// object: any copy is a store some component writes through un-indexed.
	if regStore != srv.store {
		t.Fatalf("registry store %T is not the server's store %T", regStore, srv.store)
	}
	if !isRawStore(regStore) {
		t.Fatalf("registry store %T is a decorator; the server's store must be the raw store", regStore)
	}

	srv.startSearchIndexing()
	t.Cleanup(func() {
		srv.bgCancel()
		srv.bgWG.Wait()
	})
	if got := database.GetGlobalStore(); got != srv.store {
		t.Fatalf("global store %T is not the server's store after startSearchIndexing", got)
	}

	if _, err := regStore.CreateBook(&database.Book{
		ID: "b1", Title: "Original Heading", FilePath: "/library/b1.m4b", Format: "m4b",
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	live.Drain(t)
	if ids := liveIDs(t, srv, "title:original"); len(ids) != 1 || ids[0] != "b1" {
		t.Fatalf("after create, title:original hits = %v, want [b1]", ids)
	}

	book, err := regStore.GetBookByID("b1")
	if err != nil || book == nil {
		t.Fatalf("get: %v", err)
	}
	book.Title = "Zebra Quantum"
	if _, err := regStore.UpdateBook("b1", book); err != nil {
		t.Fatalf("update: %v", err)
	}
	live.Drain(t)
	if ids := liveIDs(t, srv, "title:zebra"); len(ids) != 1 || ids[0] != "b1" {
		t.Errorf("after UpdateBook through the registry store, title:zebra hits = %v, want [b1]", ids)
	}
	if ids := liveIDs(t, srv, "title:original"); len(ids) != 0 {
		t.Errorf("after UpdateBook, the stale title still matches: title:original hits = %v, want none", ids)
	}
	// The same holds for the server's own store: the one object.
	book.Title = "Yak Quantum"
	if _, err := srv.store.UpdateBook("b1", book); err != nil {
		t.Fatalf("update via server store: %v", err)
	}
	live.Drain(t)
	if ids := liveIDs(t, srv, "title:yak"); len(ids) != 1 {
		t.Errorf("after UpdateBook through the server store, title:yak hits = %v, want [b1]", ids)
	}
}
