# 0006 — JBang build-time pipeline: from single-source scripts to Brewlet artifacts

## Status

Accepted and implemented in the Brewlet CLI (`brewlet jbang-push`) and Maven
plugin (`<jbangSource>`).

## Motivation

[JBang](https://www.jbang.dev/) lets Java developers write and run single-source
scripts (`.java`, `.jsh`) with inline dependency declarations (`//DEPS`) — no
project structure required. Many utilities, batch jobs, and demo workloads are
already distributed as JBang scripts.

This proposal adds JBang as a build-time pipeline stage: a developer authors a
JBang script and publishes it to a Kubernetes cluster via Brewlet without
needing a full Maven project. JBang is invoked **only at build time**, on the
developer's machine or in CI. No JBang installation is required on Kubernetes
nodes; the produced artifact is a standard Brewlet OCI image.

## Design

The core insight is that `jbang export portable` already produces exactly the
artifact shape Brewlet expects:

```
jbang export portable --out <dir> Hello.java
```

produces:

```
<dir>/
  Hello.jar          # thin compiled app JAR (Main-Class in manifest)
  lib/
    dep-a.jar        # dependency JARs, flat
    dep-b.jar
```

This maps directly onto Brewlet's existing layered classpath model:

| JBang export output | Brewlet artifact component             |
|---------------------|----------------------------------------|
| `Hello.jar`         | primary JAR layer (`jar.layer.v1+jar`) |
| `lib/*.jar`         | classpath layer (`classpath.layer.v1+tar`) |
| `Main-Class` attr   | `entry.mainClass` in launch config     |

The launch config produced is:

```json
{
  "schemaVersion": 1,
  "mainJar": "Hello.jar",
  "entry": {
    "mode": "classpath",
    "mainClass": "com.example.Hello",
    "classPath": ["Hello.jar", "lib/*"]
  }
}
```

When the JBang script has no `//DEPS`, `jbang export portable` produces a
self-contained fat JAR with no `lib/` directory. In this case the artifact
falls back to `entry.mode=jar` (standard `java -jar`) and is published without
a classpath layer.

## CLI — `brewlet jbang-push`

A new subcommand handles the full pipeline:

```
brewlet jbang-push <source> <ref> [--store DIR] [--format image|artifact] [--arch …] [--no-arch] [--jbang BIN]
```

- `<source>` — `.java`/`.jsh` path or a JBang alias (e.g. `hello@jbangdev`)
- `--jbang` — override the jbang binary (`$JBANG` env var or `jbang` on PATH otherwise)
- All other flags have the same meaning as `brewlet push`

Internally:
1. Creates a temp directory.
2. Runs `jbang export portable --out <tmpdir> <source>`.
3. Finds the single top-level JAR.
4. If `lib/` contains JARs: reads `Main-Class`, builds classpath config, packs `lib/` as a reproducible `classpath.layer.v1+tar`.
5. Calls the existing `artifact.Store.PushRunnableImageWithOptions` (or `PushWithCDS` for `--format artifact`).

### Example

```bash
# Single-source hello-world (no deps)
brewlet jbang-push Hello.java demo/hello:1.0

# Script with //DEPS declarations
brewlet jbang-push orders.java apps/orders:2.3 \
  --store ./target/oci
```

## Maven plugin — `<jbangSource>`

The `brewlet:push` goal gains two new optional parameters:

| Parameter       | Property               | Description |
|-----------------|------------------------|-------------|
| `jbangSource`   | `brewlet.jbangSource`  | Path or alias of the JBang source to export before pushing |
| `jbangBinary`   | `brewlet.jbangBinary`  | JBang binary (default: `jbang` on PATH) |

When `<jbangSource>` is set:
1. `jbang export portable --out target/jbang-export <jbangSource>` is run.
2. The exported JAR replaces `<jarFile>` (the project's primary artifact is ignored).
3. `lib/` is packaged as a classpath layer via `LayerBuilder.buildFromDirectory`.
4. `entryMode` and `layered` are set to `classpath` and `true` respectively so
   `buildConfig()` emits the correct classpath entry config.
5. The rest of the push flow runs unchanged.

The export output lands in `target/jbang-export/`, cleaned by `mvn clean`.

### Example

```xml
<plugin>
  <groupId>sh.brewlet</groupId>
  <artifactId>brewlet-maven-plugin</artifactId>
  <version>0.1.0</version>
  <configuration>
    <image>registry.example.com/team/hello:${project.version}</image>
    <jbangSource>src/main/java/Hello.java</jbangSource>
  </configuration>
  <executions>
    <execution>
      <goals><goal>push</goal></goals>
    </execution>
  </executions>
</plugin>
```

Or to publish without a Maven project at all:

```bash
mvn sh.brewlet:brewlet-maven-plugin:0.1.0:push \
  -Dbrewlet.image=registry.example.com/team/hello:1.0 \
  -Dbrewlet.jbangSource=Hello.java
```

## Trade-offs and non-goals

**No JBang at runtime.** JBang's dependency resolver, JDK downloader, and cache
are never involved at pod start. The OCI artifact carries pre-resolved,
pre-compiled bytecode — the same guarantee as a standard Maven build.

**Online dependency resolution at build time.** When a JBang script declares
`//DEPS`, JBang resolves them from Maven Central during export. This is the
developer's machine (or CI) resolving deps, not the cluster. Supply-chain teams
that require all dependencies to be pre-approved may want to use the managed
dependency bundle path (`brewlet dependency-bundle`) instead.

**No source layers.** This proposal intentionally does not store `.java` source
in the OCI artifact. The deployed artifact contains only compiled bytecode
(plus pre-resolved deps). Source provenance, if needed, is an SBOM/attestation
concern orthogonal to this feature.

**JPMS (module-path) scripts.** JBang does not produce modular JARs; `jbang
export portable` always yields a classpath-mode JAR. Module-path support would
require a dedicated `jbang export` variant or a post-export annotation step.
