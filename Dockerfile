# One image with the three LabShop programs: shop, kitchen and payfast.
# Dependencies are in vendor/, so the build needs no internet.
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o /out/ ./shop ./kitchen ./payfast

FROM scratch
COPY --from=build /out/ /app/
USER 10001
