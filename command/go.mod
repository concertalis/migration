module github.com/concertalis/migration/command

go 1.27

require (
	github.com/concertalis/console v0.2.0
	github.com/concertalis/migration v0.1.0
)

require github.com/concertalis/persistence v0.1.0 // indirect

replace github.com/concertalis/migration => ../
