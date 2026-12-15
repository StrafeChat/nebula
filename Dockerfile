FROM golang:1.26.12-alpine3.24 AS build

# go.mod pins the language version; if it moves ahead of this image, fetch the
# toolchain it asks for rather than failing an operator's first build outright.
ENV GOTOOLCHAIN=auto

ARG VCS_REF

WORKDIR /app

RUN apk add --no-cache ca-certificates git

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-X github.com/StrafeChat/nebula/internal/buildinfo.Revision=$VCS_REF" -o nebula ./cmd/nebula

# Fetch the emoji artwork sets nebula seeds into the store so the client renders emoji from
# this instance, not a third-party CDN (scripts/fetch-emoji.sh; licences credited in the web
# client's CREDITS.md). Set --build-arg FETCH_EMOJI=0 to build offline; nebula then simply
# serves no bundled emoji and clients fall back to the system font.
ARG FETCH_EMOJI=1
RUN if [ "$FETCH_EMOJI" = "1" ]; then \
      apk add --no-cache bash curl tar && bash scripts/fetch-emoji.sh /app/emoji; \
    else mkdir -p /app/emoji; fi

FROM alpine:3.24

WORKDIR /app

# A new value (deploy's update.sh sets one each run) re-applies Alpine's package updates
# instead of reusing the layer from the first build.
ARG OS_PACKAGES_REFRESH=
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates && update-ca-certificates

COPY --from=build /app/nebula /app/nebula
COPY --from=build /app/emoji /app/emoji

ENV DATA_DIR=/data \
    EMOJI_ASSETS_DIR=/app/emoji
EXPOSE 4010

CMD ["/app/nebula"]
