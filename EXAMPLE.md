# Example: Splitting a flat package into subpackages

This example walks through using `gorelo` to refactor a single `app` package
into focused subpackages — `server`, `db`, and `service` — while renaming
private identifiers to exported ones so they work across package boundaries.

## Before

A flat package `app/` with everything in one place:

```
app/
    server.go      — Server, serverOptions, handleRequest, ...
    db.go          — DB, dbOptions, runMigrations, ...
    service.go     — Service, serviceOptions, processJob, ...
    main.go        — wires everything together
```

```go
// app/server.go
package app

type serverOptions struct {
	addr    string
	maxConn int
}

type Server struct {
	opts serverOptions
	db   *DB
}

func newServer(opts serverOptions, db *DB) *Server {
	return &Server{opts: opts, db: db}
}

func (s *Server) handleRequest() error {
	return s.db.queryRow()
}
```

```go
// app/db.go
package app

type dbOptions struct {
	dsn     string
	maxIdle int
}

type DB struct {
	opts dbOptions
}

func newDB(opts dbOptions) *DB {
	return &DB{opts: opts}
}

func (d *DB) queryRow() error {
	return nil
}

func (d *DB) runMigrations() error {
	return nil
}
```

```go
// app/service.go
package app

type serviceOptions struct {
	workers int
	retries int
}

type Service struct {
	opts   serviceOptions
	server *Server
}

func newService(opts serviceOptions, server *Server) *Service {
	return &Service{opts: opts, server: server}
}

func (s *Service) processJob() error {
	return s.server.handleRequest()
}
```

```go
// app/main.go
package app

func Run() error {
	d := newDB(dbOptions{})
	if err := d.runMigrations(); err != nil {
		return err
	}
	s := newService(serviceOptions{}, newServer(serverOptions{}, d))
	return s.processJob()
}
```

## Rules file

Create `gorelo.rules`:

```
# Each group moves declarations to a new subpackage and renames
# private identifiers to exported ones so they're accessible
# across packages.

# --- server package ---

server/server.go <-
    Server
    serverOptions=Options
    newServer=New

# Server methods follow automatically. Service calls handleRequest,
# and handleRequest calls queryRow, so after the split
# both methods must be exported. Exporting Server fields is optional
# because accesses from Server methods stay in the same package.

server/server.go <-
    Server.handleRequest=HandleRequest
    Server.opts=Opts
    Server.db=DB

# --- db package ---

db/db.go <-
    DB
    dbOptions=Options
    newDB=New

db/db.go <-
    DB.queryRow=QueryRow
    DB.runMigrations=RunMigrations
    DB.opts=Opts

# --- service package ---

service/service.go <-
    Service
    serviceOptions=Options
    newService=New

service/service.go <-
    Service.processJob=ProcessJob
    Service.opts=Opts
    Service.server=Server
```

## Running

Preview the changes first:

```bash
gorelo check gorelo.rules
```

Then apply:

```bash
gorelo apply gorelo.rules
```

## After

```
app/
    server/
        server.go   — Server, Options, New, HandleRequest
    db/
        db.go       — DB, Options, New, QueryRow, RunMigrations
    service/
        service.go  — Service, Options, New, ProcessJob
    main.go         — updated imports and references
```

This is the output of `gorelo apply gorelo.rules` on the code above.
The fields of the `Options` types stay unexported because no rule
renames them. `server.go` and `service.go` import `app/db` and
`app/server` as `appdb` and `appserver`, because the parameters named
`db` and `server` would otherwise shadow the package names.

```go
// app/server/server.go
package server

import (
	appdb "app/db"
)

type Options struct {
	addr    string
	maxConn int
}

type Server struct {
	Opts Options
	DB   *appdb.DB
}

func New(opts Options, db *appdb.DB) *Server {
	return &Server{Opts: opts, DB: db}
}

func (s *Server) HandleRequest() error {
	return s.DB.QueryRow()
}
```

```go
// app/db/db.go
package db

type Options struct {
	dsn     string
	maxIdle int
}

type DB struct {
	Opts Options
}

func New(opts Options) *DB {
	return &DB{Opts: opts}
}

func (d *DB) QueryRow() error {
	return nil
}

func (d *DB) RunMigrations() error {
	return nil
}
```

```go
// app/service/service.go
package service

import (
	appserver "app/server"
)

type Options struct {
	workers int
	retries int
}

type Service struct {
	Opts   Options
	Server *appserver.Server
}

func New(opts Options, server *appserver.Server) *Service {
	return &Service{Opts: opts, Server: server}
}

func (s *Service) ProcessJob() error {
	return s.Server.HandleRequest()
}
```

```go
// app/main.go
package app

import (
	"app/db"
	"app/server"
	"app/service"
)

func Run() error {
	d := db.New(db.Options{})
	if err := d.RunMigrations(); err != nil {
		return err
	}
	s := service.New(service.Options{}, server.New(server.Options{}, d))
	return s.ProcessJob()
}
```

Consumer code in `main.go` (and any other package that imports `app`) is
automatically updated to use the new package paths and exported names.

## Generating backward-compatibility stubs

If you want to keep the old `app.Server` etc. working during a transition
period, add the `@stubs` directive, either as a line in `gorelo.rules` or
as an argument:

```bash
gorelo apply @stubs gorelo.rules
```

This generates `//go:fix` type aliases and wrapper functions in the original
package so existing consumers continue to compile while you migrate them
incrementally.
