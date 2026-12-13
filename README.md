# tt-repost-checker

сборка:

go mod init ttwatch
go get github.com/go-rod/rod@v0.116.2
go mod tidy
go build -ldflags="-s -w" -o ttwatch.exe .
.\ttwatch.exe
