# Mini Build System

A Go build tool that uses GCC to compile C programs. It runs targets in dependency order and skips up-to-date targets. Previous built outputs can be downloaded from AWS S3 if fingerprints match

## start

Run from the repo root on Linux or WSL with GCC and the Go version in `go.mod`. 

```bash
go run . build app
./build/app
```

For a parallel build, run go run . build -j 4 app. The -j flag sets the maximum number of concurrent jobs and defaults to 1.

The app prints `Parsed digit: 7`. Run the build again to see if unchanged targets skip.

## How it works

- `buildtool.json` contains targets, their inputs and outputs, and the commands that build them.
- A workspace lock ensures only one build process can at a time update outputs and build records in the same checkout.
- SHA-256 fingerprints are generated to track input files, commands, compiler executable’s checksum and target platform. Output checksums catch changed or incomplete output files.
- Declare every project file that affects a target’s output, including headers, in `buildtool.json`.
- Each target writes to a temporary path. The tool moves the finished output into place before saving its build record. After an interruption, the next build cleans up leftover temporary files and rebuilds what is required.

## Benchmarks

Median wall-clock time over three trials on WSL with 32 generated C files and one link target. The CLI was built before timing, and clean builds and S3 restores started in fresh workspaces.

| Scenario | Median |
| --- | ---: |
| Clean build, `-j 1` | 13.10 s |
| Clean build, `-j 2` | 6.45 s |
| Clean build, `-j 4` | 3.25 s |
| Unchanged rebuild, `-j 4` | 0.07 s |
| S3 restore, `-j 4` | 4.79 s |

The clean `-j 4` build was **4.03× as fast** as `-j 1`. Each S3 trial restored all 33 artifacts with zero GCC commands. On this workload, the restore took 1.54 s longer than compiling locally with four jobs.

## Optional S3 cache

Both checkouts used the same Docker image. The second downloaded all three artifacts from S3 with zero GCC commands. The restored app printed Parsed digit: 7.

<details>
<summary>Reproduce the S3 demo</summary>

Use a private bucket, an AWS profile with read and write access to it, and the same GCC toolchain for both builds. From the root of a fresh checkout, replace the placeholders below and run:

```bash
export S3_BUCKET='your-bucket-name'
export AWS_PROFILE='your-profile-name'
export AWS_REGION='your-bucket-region'


go run . build app
mv build build-before-restore
go run . build app
./build/app
```

The first build fills any missing cache entries. The second should restore all three outputs from S3 and print `Parsed digit: 7`.

</details>

## Tests

```bash
env -u S3_BUCKET go test -count=1 ./...
```

The tests cover dependency order, cycles, incremental builds, and recovery after failures and process kills.

