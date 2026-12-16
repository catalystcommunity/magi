# Build from the repository root:
#   docker build -f primitives/release/Dockerfile -t localhost:30500/magi/release:<tag> .
# The binary is static (musl), on the static base of the Go services, as
# the image that the release step of Magi builds (magi/compose/release.go).
FROM rust:1.89-bookworm AS build
RUN rustup target add x86_64-unknown-linux-musl
# ring has C code. With no musl-gcc, the C compiler of the image builds it,
# as in the build script of the release step.
ENV CC_x86_64_unknown_linux_musl=cc
# The crate lib/authn-rs is a path dependency (../../lib/authn-rs), so the
# build keeps the paths of the repository.
WORKDIR /src/primitives/release
COPY lib/authn-rs/Cargo.toml lib/authn-rs/Cargo.lock /src/lib/authn-rs/
COPY lib/authn-rs/src /src/lib/authn-rs/src
COPY primitives/release/Cargo.toml primitives/release/Cargo.lock ./
# Cache dependencies in a separate layer.
RUN mkdir src && echo 'fn main() {}' > src/main.rs && touch src/lib.rs \
 && cargo build --release --locked --target x86_64-unknown-linux-musl && rm -rf src
COPY primitives/release/src ./src
COPY primitives/release/testdata ./testdata
RUN touch src/main.rs src/lib.rs && cargo build --release --locked --target x86_64-unknown-linux-musl

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /src/primitives/release/target/x86_64-unknown-linux-musl/release/magi-release /usr/local/bin/magi-release
USER 65532:65532
ENV MAGI_LISTEN=:8080 MAGI_RELEASE_DATA=/var/lib/magi-release
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/magi-release"]
