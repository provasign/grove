# Changelog

## v0.75.7 - 2027-01-01

Java answers: no class of another module's copy, no call left out without a word. **Java indexes are rebuilt once.**

- **A link made by name goes to the copy of a class that the code is compiled with.** Where two modules declare the same class, links that no compiler made went to both: tests, anonymous classes and overrides of `guava/` were linked to `android/guava/` as well. The build files that tell the compiler pass which copy is meant now tell it for these links too (Maven and Gradle). Where no build file says it and both are equally near, both stay.
- **Calls in the fields and initializers of an anonymous class are found.** They were dropped: the class has no name, so they had no caller. The caller is the code that makes the class. The same for the superclass constructor that `new Base(1) { }` calls.
- **The compiler says what an anonymous class extends.** It was matched by name.
- **A use that the compiler resolved and the index has no place for is reported** by `index`, with the number.
- **A Java file whose package changes in place updates the code that used it.** Updated indexes kept the old links.
- **A directory for benchmarks or examples is compiled with what its module's tests use**, as far as the choice between copies goes.
- New: `Engine.ResolvedCallLines`, the lines on which a compiler resolved a call of a name.

## v0.75.6 - 2027-01-01

Change impact on a class that two modules each have a copy of. An index is not rebuilt.

- **A copy can be picked by its file.** A scope matched every path that contains it, so `guava/X.java` also meant `android/guava/X.java` and the first copy could not be chosen. A scope that is a file's own path now means that file.

## v0.75.5 - 2027-01-01

Security and crashes. **If you index repositories you do not trust, please update.** An index is not rebuilt.

- **Untrusted mode runs nothing that `.git/config` names.** git runs the program in `core.fsmonitor` on a mere `git ls-files`, which Grove used, and on the `git status` that `go list` makes for a main package. An unpacked archive or a shared checkout brings its `.git/config` along.
- **Untrusted mode holds for every spelling of the repository's path.** It was recorded for the path as given. Opened by a relative path or through a symbolic link, the repository was analyzed as a trusted one.
- **Untrusted mode starts no C compiler.** `go list -export` compiled the repository's cgo packages.
- **`go env` is asked outside the repository**, with the installed toolchain and without the user's environment. Inside it, a `toolchain` line in `go.mod` made the go command download another one.
- **Nothing is read or written through a link in `.grove`, or through `.grove` as a link.** git stores symbolic links, so a clone could bring one. Grove changed the permissions of the folder it led to, removed `home` and `go-build` in it, and wrote its files there. A repository like that is not opened, and the message says which link to remove. Whoever keeps `.grove` on another disk through a link has to change that.
- **An index that the repository has committed is not used in untrusted mode.** Its author decided what it said.
- **A link to a file that is left out is left out.** `settings.py -> .env` had the values of `.env` in the index. The same for ignored files and for `.git`.
- **References and uses of fields are searched in the files the index reads.** The scans a query makes also read ignored files and links that led out of the repository, and hung on a named pipe.
- **The commit an index notes is a commit.** `.git`, as a file, could lead to any file of the user's, whose text was then stored in its place.
- **A `//line` comment in Go no longer decides which file is opened.** Calls in generated code now have the line they are on, not the one in the grammar. An index that has such code gets them when the file changes, or with `--force`.
- **Tokens in lockfile keys are taken out.** `lib@git+https://user:TOKEN@host/...` in a pnpm or Bun lockfile was split at the last `@`, and the token ended up in the package's name. Also taken out: `jwt`, `sas` and `authorization` parameters, `_authToken`, tokens after `#` and `;`, and those in the notes on unlocked build files.
- **A NuGet package name cannot leave the packages folder.**
- **A crafted or unfinished file no longer ends the process**: strings nested 1,000 deep in Kotlin, an empty name in backticks (`x.` and two backticks, as an editor has it while you type), a blank dependency in `Cargo.lock`, a broken .NET assembly, two class files that name each other as the outer class, and deeply nested code in a references query. A panic in one analyzer is now that analyzer's failure, which the index reports, and the others run.
- **A `.gitignore` rule with many `**/` is matched at once.** One with fourteen took a minute for a single file.
- **The installers refuse a download they cannot verify.** On Windows a wrong checksum was printed as "no checksums" and the file installed. Both installers went on without a checksum file.
- **A release appears with its checksums, and only when every build succeeded.**
- **`THREAT_MODEL.md` says what indexing runs.** It claimed that ordinary indexing runs no code of the repository. In the default, trusted mode it does, as a build would.

## v0.75.4 - 2027-01-01

- **A type in a Java or Kotlin signature is the one its file names** (`internal/graph/javamentions.go`). Each name in a signature was linked to every class of that name in the files that are imported: `Request` to dozens of them, also where the file imports one from a library and where it is a type parameter (`<Request extends ActionRequest>`). In v0.75.3 parents and constructors were put right; this is the same for `uses-type`, so change impact on a class no longer lists the users of another one. Of a class that two modules declare the nearest is meant.
- **What javac found for a name rules out other guesses for it**, as for Go, for uses and for parents: a class whose parent two modules declare keeps the one that is meant.
- **A Java name inherited through `Outer.Base` is found**, whatever other classes are called `Base`.
- **A Java file whose folder is not that of its package goes by what it declares** (`internal/core/javapackage.go`). Elasticsearch generates five classes of `org.elasticsearch.compute` into `org/elasticsearch/xpack/compute`. Without the compiler, v0.75.3 no longer found their parent, and calls to such a class through an import were missing before that.
- **A package whose name ends like a source folder is a package** (`javaFlat`). `com.acme.test`, and packages that end in `tests`, `main`, `java`, `kotlin`, `source`, `sources` or `src`, were read as sources put together in one place. A library's `Base` was then linked to the `Base` in such a package, and a file of such a package saw every class of a name. Since v0.75.3.
- **A Kotlin import finds a class that lies in another folder than that of its package.** Kotlin does not tie a package to a folder. Since v0.75.3 a class in `widgets/impl/Base.kt` of the package `com.app.widgets` lost those that import it. The file now says its package, as a Java file does, and an import names the class of that package only: `import java.lang.Runnable` no longer links to a `Runnable` of the repository.
- **A Kotlin import renamed with `as` is known by that name only**, for parents, uses and library references. An import goes before a class of the same name in the file.
- **Untrusted mode does not use the Java classpath an earlier, trusted run recorded** (`javacClasspathCachedContexts`). The record lies in `.grove`, and it names the project's own build output. javac loads classes from there and starts the compiler plugins it finds, whatever `-proc:none` says. A branch that is not trusted could add a plugin to `target/classes`, and indexing it in untrusted mode ran it. javac is now always given a class path and an empty plugin path.
- **Child tools no longer run in the shared temporary directory** (`privateWorkDir`). The resident javac worker, node and cargo ran there, and each looks for code where it runs: classes, `node_modules`, a toolchain file. On a machine with several users, another user's code ran as the user who indexed. They run in a directory of the user's own.
- **The time a large file may take to parse is the one Grove sets.** v0.75.2 raised it to 30 seconds and 30 more per megabyte, but the parser below stopped after 2 seconds of its own, so the change had no effect. A 9 MB C++ header that takes 2.8 seconds now keeps what it declares.
- **Built with Go 1.26.12** (was 1.26.3, which has GO-2026-6088 in `encoding/xml`, reachable from the readers of .NET and Maven files).
- **ExtractorVersion and ResolverVersion bumped**: an existing index rebuilds once.

## v0.75.3 - 2026-12-31

- **A Java or Kotlin class has the parent its file names, not every class of that name** (`internal/graph/javanames.go`). `class KqlBaseParser extends Parser`, with `Parser` imported from a library, was linked to each class called `Parser` in the repository, beside the right answer where the compiler had one. The name is now followed as the language does: the classes around it and what they inherit, the imports, the package, the imports on demand. A name that leads nowhere is a library's. The same holds for the constructors that `new X()` and `super(...)` call in Java. Kotlin keeps the outer name of a parent (`Dns.Callback` is not the `Callback` of the package); where its folders do not show the package and the file does not say either, all classes of the name stay possible.
- **The subclasses a sealed Java type permits are not its parents.** In `sealed interface IntBlock extends Block permits IntArrayBlock` the link went the wrong way round, and the one to `Block` was missing. A bound in type arguments (`implements Iterable<? extends Entry>`) is not a parent either.
- **An update redoes what a class inherits when a parent further up changes**, also in files that do not import it.
- **ResolverVersion bumped**: an existing index is resolved again once.

## v0.75.2 - 2026-12-31

- **An update of a very large Java or Kotlin repository takes about half the time** (`importedFiles`). To find the files of a package, every file went through every directory. They are looked up now. One edited and one added file in Elasticsearch, without compilers: 211 s before, 115 s now, of which this step was 101 s and is 1.3 s. The index is the same, row for row (7.7 million edges).
- **What a large file declares no longer depends on how busy the machine is.** Reading a file stopped after 5 seconds, whatever its size, and what was left out was not reported. `simdjson.h` (7.7 MB) needs half of that on an idle laptop, and had 1,100 symbols fewer on a busy one. The limit is now 30 seconds and 30 more for each MB. An index that was cut short this way is put right by `--force`.

## v0.75.1 - 2026-12-31

- **The Java pass finishes on very large repositories** (`javac_resolver.java.txt`). Its result was joined into one string after the analysis, which needed the result's size in memory once more. On Elasticsearch (22,935 files) that ended in `OutOfMemoryError` with all the work done, and Java calls stayed name-based. The result is now written out in pieces, and the filter for repeated entries keeps those of one file, not of all.
- **The Java pass no longer slows down with the square of the repository.** Each use of a type from outside the project was looked up by going through every project file.
- **An index run uses less memory where there is little.** The Go runtime let garbage grow to the size of the data in use, whatever the machine had: indexing Elasticsearch took 10 GB. `grove` now sets a soft limit of two fifths of the machine's or container's memory (`LimitMemory`, for programs that embed Grove; `GOMEMLIMIT` overrides it). With the limits of a 16 GB machine the same run peaks at 8 GB, javac included. The compiler's answer is read entry by entry, from a file, once javac has given its own memory back.
- **A repository vendored as a workspace is type-checked** (Kubernetes). A `vendor` directory written by `go work vendor` can only be read with the repository's own `go.work`, which was always off, so `go list` stopped with "inconsistent vendoring" and all Go calls were name-based. Any other `go.work` in the repository stays off, as before.

- **A type name in Java stands for what the language says it does** (`internal/native/javatypes.go`): the enclosing classes and what they inherit, the imports, the package, the imports on demand. Before, a name that was in none of these went to the only type of that name in the repository, so `java.util.Map` led to a test's nested class `Map`, and `JsonTypeInfo.Id` of a library to any `Id`. Compared with what javac resolves, precision went from 93.6% to 99.1% on jackson-databind and from 92.7% to 96.4% on gson; recall from 66.9% to 96.9% on dubbo, where many names are declared more than once.
- **A Java class that two modules declare: the build files say which one is meant** (`internal/native/javamodules.go`: `pom.xml` with parents, scopes and test jars; Gradle's `project(...)` and `projects.x`). A module that depends on `beta` was linked to the copy in `alpha`, which comes first in the alphabet. And the module whose copy came second was compiled without the modules it depends on, so its calls into them were guesses or missing. On guava, which has every class twice, 58,157 calls between modules are confirmed by the compiler, 31,399 before; on dubbo the guessed Java calls went from 10,529 to 3,477, and every link between modules follows a `pom.xml`. A repository without duplicate classes is compiled as before. Without build files the nearest copy is meant; between two equally near ones a call stays a guess at both.
- **An incremental index holds the same Java type uses as a full one.** The old rule made a file's answers depend on every type name in the repository, which no incremental run can follow. A type that classes in other packages inherit now reaches those packages too. Over 20 commits of jackson-databind each updated index equals a new one, row for row, with no full pass and in the time it took before.
- **An index says which compiler analysis it still waits for** (`Status.Pending`, `IndexResult.Pending`): the analyzer, the number of changed files, how the last attempt ended, and whether older facts are still there for them. It is stored in the index, so a run that changes nothing says it too, and so does a copy on another machine.
- **A pass that ran out of time gets more of it on another machine as well.** The count of timeouts was kept only in the retry schedule, which Prism leaves out of a saved index: every CI run started again with the time that had just been too short. After the first timeout the next index run tries again at once.
- **ResolverVersion bumped**: an existing index is resolved again once.

## v0.75.0 - 2026-12-28

- **A C# method that returns a tuple has callers.** In `(int a, int b) Pair(int x)` and `Task<(int, int)> Pair(int x)` the result was read as the parameters, so a call `Pair(1)` did not fit and was dropped.
- **`DiffSymbols` reports a lost `export` and a changed decorator or attribute**, also when the text of the declaration is the same: `export` taken off a TypeScript function, `@property` off a Python method.
- **Manifests in UTF-16, with a byte order mark, or in Latin-1 XML are read.** They were taken for empty or broken.
- **Go modules by what is fetched.** With `replace old => fork v1.2.0` a resolved module says which one is fetched. In a `go.work` the highest version is selected first and the replacements of all its members apply. The module graph has the edges of a replaced module that `go.mod` does not list.
- **pnpm lockfile version 5**: a scoped package with a peer suffix has its own name and version.
- **ResolverVersion bumped**: an existing index is resolved again once.

## v0.74.6 - 2026-12-27

- **A TypeScript or JavaScript method has its own decorators only** (astkit v0.16.12). It also got those of every method before it in the class, so in a NestJS controller each route carried its neighbours' `@Get`, `@Header` and guards, and change impact on a decorator listed methods that do not use it. Decorators on classes and fields (`@Injectable()`, `@Entity()`, `@Column()`) were missing. On the NestJS repository 419 wrong edges are gone.
- **A class of thousands of methods is read in under a second.** 8,000 took 20.
- **ExtractorVersion bumped**: an existing index rebuilds once.

## v0.74.5 - 2026-12-27

An index could stay wrong until `--force`: a run that was stopped, a second process, or a compiler that failed left callers out, and nothing said so. Update if you keep an MCP server running or index large repositories.

- **An index run that stops halfway is finished by the next one** (`internal/index/unfinished.go`). A run replaces the changed files first and writes the edges last. Stopped in between (Ctrl-C, a caller's timeout), it left files without edges that no longer counted as changed. What a run is about to replace is now noted before it starts, and the next run works through those files again, only those. `IndexNeedsRefresh`, `CheckIntegrity` and `Reader.State` say when an index is unfinished, and `Reader.State` names the last commit that was indexed to the end.
- **A long-lived engine notices what another process indexed** (`Indexer.Generation`). It went on answering from its own older graph, and its next index wrote the older edges back over the other's. The store now carries a number that every write changes.
- **A long-lived engine keeps Python callbacks and library references.** The first edit of any file dropped every record of a function stored in one place and called in another, in memory and in the store. The same was true of library references in PHP, Rust, Kotlin and C#.
- **A compiler pass that fails or runs out of time is made up for.** After the first full pass, a later failure counted as done, and the files changed in that run kept no compiler edges. They are now remembered per compiler and included in its next pass, which gets twice the time after a timeout. With no change to index, a run says what is still missing and tries again when it is due. A repository where a compiler finds nothing to resolve counts as done; it was tried again for as long as the index lived.
- **A compiler that is missing for a while, or turned off, is made up for too.** An edit, a forced run or an upgrade without `go` or a JDK on `PATH`, or with native analysis disabled, left the index without those compiler edges after the tool was back. Installing rust-analyzer now runs the Rust pass again.
- **Stale edges are gone after** a deleted TypeScript file that re-exported others, a nested `go.mod` added or removed, a deleted file others import, a Rust module or re-export taken out of `lib.rs`, and a Go type no longer passed as an interface it does not satisfy.
- **A TypeScript type declared in several tests of one file keeps its uses** when the file is checked again.
- **A call through a library interface is kept when a weaker guess for it is dropped**: gin's `w.Header()` on an `http.ResponseWriter` reaches the types that implement it. The full index lacked these; an incremental one had them.
- **Go repositories that keep every module below the root are linked** (`services/a/go.mod`, no `go.mod` at the top). Their imports and calls had no compiler-side edges at all. They are resolved from source and the module files, without the type checker, and the index says so. Calls resolved this way now carry their positions.
- **A build tool stops at its deadline with everything it started.** A Gradle wrapper that starts Gradle as a child held the index for as long as that child ran.
- **A Maven or Gradle classpath that was only partly resolved is asked for again** by `--force`, and when `GROVE_BUILD_ENV` names another variable. The partial one was kept until a build file changed. Asked again, the build may use the network even where the local repository has a part, and a worse answer does not replace a better one. Every `*.gradle`, `*.gradle.kts`, `*.versions.toml` and lock file, and the code in `buildSrc` and `build-logic`, now counts as a build file.
- **Generated files no longer take time by the square of their size** in Go, C#, C++, PHP, Java and JavaScript. One function with 16,000 calls took 41 seconds and takes under one.
- **Lowering the edge confidence floor brings the edges back** that the old floor kept out.
- **A file that is not UTF-8 cannot crash a change preview.**
- **The TypeScript pass of a one-time run takes any number of files.** The list went through an environment variable, which Linux limits to about 2,900 names.
- **Untrusted mode with `TMPDIR` inside the repository** no longer finds the repository's own `typescript`.
- **ResolverVersion bumped (v80)**: an existing index rebuilds once, which also repairs one damaged by the above.

## v0.74.4 - 2026-12-27

A bill of materials for a Python project left packages out and did not say so.

- **`requirements.txt` is read as pip reads it** (`internal/manifest/requirements.go`): the files it includes with `-r`, continued lines, `===`, and entries installed from a URL or a directory. `corp @ git+https://…` in a compiled file is listed, without a version. `git+https://…` was read as a package called `git`.
- **`UnlockedManifests` names the Python build files whose packages are not listed**: a second requirements file, `requirements.txt` beside a lockfile that does not hold its packages, `setup.py`, `setup.cfg`, a Conda `environment.yml`, and entries that do not say which package they are. `setup.py` is not run.

## v0.74.3 - 2026-12-27

Security fixes from a review of the whole engine. Update if you index repositories you do not trust, or share what Grove reads of their dependencies.

- **Untrusted mode runs no Python file of the repository** (`internal/native/python.go`). The repository was on `sys.path`, and the interpreter imports more of its library while it works: a source line with an invalid escape made it load `tokenize.py` or `linecache.py` from the repository. Python 3.12 and later. The repository is now only searched for files.
- **Untrusted mode does not start the cargo a repository chooses** (`cargoMetadataCommand`). rustup's cargo obeys `rust-toolchain.toml` in its working directory, which can name a program in the repository. It now starts elsewhere.
- **cargo and rust-analyzer get no secrets** (`cargoEnv`). Both had the whole environment, and rust-analyzer runs build scripts and proc macros. They get what the tools need, `CARGO_*` and `RUSTUP_*` without tokens, and what `Config.BuildEnv` or `GROVE_BUILD_ENV` names. A crate whose build script needs another variable (`DATABASE_URL`) needs it named there.
- **The javac helper is no longer read from a predictable name in the shared temporary directory** (`privateScript`), where another user of the machine could put a program. It and the TypeScript helper are kept in the user's cache directory and checked before use, so a run leaves no file behind.
- **No credentials in dependency data** (`internal/manifest/redact.go`). A user name, password or credential parameter in a dependency's URL is dropped from versions, notes and qualifiers, which go into bills of materials.
- **Packages built from a directory or a file are marked local** for uv, Poetry, Pipenv and Composer lockfiles, as they were for npm, pnpm, Yarn and Go, so nothing asks a public service about them.
- **The Python pass takes any number of files**: the list went through one environment variable, which Linux limits to about 2,900 names. One expression nested too deeply costs that file, and no longer the pass.
- **A copy of a Go module kept in the repository under the same name uses its own packages**, not the original's. v0.74.2 linked its imports to the original.
- **ResolverVersion bumped (v79)**: an existing index rebuilds once.

## v0.74.2 - 2026-12-27

- **Go imports are linked in every module of a repository** (`internal/native/go_modules.go`). Import edges came from `go list ./...`, which names one module's packages for one platform. A nested module's files, and those the build tags leave out, had none. The `go.mod` files now say which directory an import names. On Grafana (46 nested modules) the import edges between production packages went from 60,412 to 84,405.
- **A package of another repository is no longer taken for the project's folder of the same name** (`goCallSiteEdges`). A call to `slugify.Slugify` of `github.com/Machiel/slugify` was recorded as a compiler-resolved call to Grafana's own `pkg/infra/slugify`, and change impact listed it as a caller. Grafana had 35 such calls between production packages that Go's import graph rules out, and now has none; calls inside nested modules, which that fallback was for, are resolved by module path.
- **An edit rechecks the nested modules that import the package.** An incremental index found the importers through the same one-module list.
- **ResolverVersion bumped (v78)**: an existing index rebuilds once.

## v0.74.1 - 2026-12-25

- **An empty variable is not passed to a build** (`buildEnv` in `internal/native/buildopts.go`). v0.74.0 hands Maven and Gradle their own variables. Gradle takes a `GRADLE_USER_HOME` that is set and empty for the project's directory, so indexing with one wrote `caches`, `daemon` and `native` into the repository.

## v0.74.0 - 2026-12-25

What a first run on enterprise repositories showed: builds that work in CI and not here, and one file taking a repository's Java calls with it.

- **A Maven or Gradle build is given what it is given in CI** (`internal/native/buildopts.go`). Grove ran a plain `mvn` with an environment of its own, so a `pom.xml` whose version comes from the command line (`<version>${revision}</version>`), a settings file named with `-s`, and credentials a settings file reads from the environment all failed, and every library type was unresolved.
  - **Arguments**: `Config.MavenArgs` (the repository's own configuration), `Config.UserMavenArgs` and `GROVE_MAVEN_ARGS` (the person's or the CI job's), `MAVEN_ARGS`, and `MAVEN_CLI_OPTS`, the name GitLab's Maven template uses. Options that hide or reorder the log the classpath is read from (`-q`, `-l`, `-T`) and goals are dropped. `MAVEN_ARGS` was read for a timeout before and never reached Maven.
  - **Environment**: the build tools' own variables (`MAVEN_OPTS`, `GRADLE_OPTS`, `GRADLE_USER_HOME`, `JAVA_TOOL_OPTIONS`, ...); the variables a settings file outside the repository names as `${env.NAME}`; and those `Config.BuildEnv` or `GROVE_BUILD_ENV` lists. Those a settings file inside the repository names are not passed on its word: the note says which were withheld. Compilers and analyzers still get none of them.
  - A changed `Config.MavenArgs`, `.mvn/maven.config`, `.mvn/jvm.config`, `.mvn/extensions.xml` or `.mvn/settings.xml` runs the Java pass again.
- **A file javac fails on costs that file's calls, not the repository's** (`javac_resolver.java.txt`). javac throws an `AssertionError` or a `NullPointerException` of its own on some code that does not compile: a closing brace missing before a `catch` does it on JDK 17 and 27, as do some missing library types. The whole pass was lost with it, so one half-edited file left a repository with no compiler-resolved Java call. The pass now goes on with the next class and names the files in its note. Output on 32 repositories with no such file is identical.
- **`Reader.InheritedMappings`**: the mapping annotations (Spring MVC, JAX-RS, Feign) a Java type or method takes from a supertype declared outside the repository. A controller that implements an interface of a shared library has its routes in that library's jar and none in its source. Recorded by the Java pass as `inherited-mapping` markers.
- **An index built as untrusted runs its Java pass again when it is trusted.** That pass had completed without the build's classpath, so nothing asked for it again.
- **ResolverVersion bumped (v77)**: an existing index rebuilds once.

## v0.73.0 - 2026-12-25

- **`Reader.CallersInto`: every call edge into a symbol** (`pkg/grove/reader.go`, `CallsInto` and `Overridden` in `internal/store/store.go`). `CallSitesInto` returns only the call sites a compiler fixed. A caller that asks "what may reach this" needs the rest too: C# and JavaScript calls read from the syntax tree, and dispatch edges. `CallersInto` returns the call edges of every source into the given symbols, with the lines of each call. It also returns the calls written on a declaration a target overrides or implements, as edges into the target with the reason `override`: Java records a call through an interface on the interface's method only. Read-only; nothing indexed changes.
- **A Maven repository that stops answering no longer holds an index** (`mavenArgs` in `internal/native/javac.go`). The Java pass asks Maven for the classpath, offline first and then online. Maven waits 30 minutes for a repository that accepts a connection and sends nothing. Online runs now pass `-Daether.connector.requestTimeout=30000`: 30 seconds without data ends that request, however long a download that is moving takes. A value set in `MAVEN_ARGS`, `MAVEN_OPTS` or `.mvn/` is kept. A run that could not get Maven's dependency plugin is not repeated. Measured with an empty local repository and a server that never answers: the index finishes in 5 minutes with the project's own calls resolved and the library types reported as unresolved.

## v0.72.1 - 2026-12-25

- **The "did you mean" list of a failed query is the same on every run** (`internal/graph/changeimpact.go`). A change-impact, rename-plan or missing-implementations query that finds nothing lists indexed member names near the one asked for, one entry per name, cut to ten. Which owner stood for a name shared by several types followed map iteration, so the same query on the same index printed a different list each time (seen on commons-collections with `Predicate`). Each name is now represented by its first owner in sorted order.

## v0.72.0 - 2026-12-23

The TypeScript pass needs less memory, and says so when it runs out.

- **A one-shot TypeScript run releases each project when its files are walked** (`visitProject`, `releaseProject` in `internal/native/js_ts.go`). Every program and its checker used to stay reachable until the process ended, so a monorepo's projects added up. The previous project's program also stayed in the loop's frame while the next one was built, so two were live at once. On hono (429 files, 27 tsconfigs) the pass needed about 2 GB of heap (it finished with a 2,200 MB limit and ran out of memory with 1,800 MB); it now finishes with 650 MB, in the same time when memory is not short, with identical output. Its largest single project needs more than 600 MB on its own, which is the floor. The resident worker keeps its programs on purpose and is unchanged; its memory is bounded by `GROVE_TS_WORKER_MAX_MB`.
- **Parsed files shared between projects are dropped only when the heap is short** (`shedSourceFiles`): past half the heap limit between projects, past 70% while a program is built or its files are walked (then only files that program does not hold). Dropping them after every project re-parsed the default libraries once per project and made a 40-project repository 3.6 times slower.
- **The heap limit follows the machine** (`internal/native/tsheap.go`): half the memory this process may use, between 2 GB and 16 GB, where Node's default is about 4 GB at most. On Linux a container's memory limit counts when it is lower than the machine's. `GROVE_TS_HEAP_MB` sets it. Nothing set outside reached the process before: its environment is an allowlist, so `NODE_OPTIONS` is dropped.
- **Running out of memory is reported as that**: "typescript analysis ran out of memory at a 4096 MB heap limit in project packages/web/tsconfig.json (4310 files); set GROVE_TS_HEAP_MB to raise it (for example GROVE_TS_HEAP_MB=8192)". It used to read "typescript language service bootstrap failed".

No change to what is indexed: the resolver version is the same.

## v0.71.0 - 2026-12-11

An index run can be watched in process.

- **`Config.OnIndexProgress`** is told each phase of every index run and its progress as they happen (`IndexProgress{Phase, Detail}`): `walking`, `parsing` ("120/900 changed files parsed"), `persisting`, `native`, `resolving`, `writing-edges`, `vacuum`, and `complete` or `failed: ...` last. It is the text `grove status` already read from the store's meta table, passed on unthrottled and without a poll, for a caller that shows a person what a long first index is doing.
- **The compiler-pass phase names the pass that is running** ("java: full pass over 3254 file(s)"), in the hook and in `grove status`. The phase used to carry no progress text, and on a first index it is the longest one (`native.Config.OnPass`).

No change to what is indexed: the resolver version is the same.

## v0.70.0 - 2026-12-11

Dependency reading: the gaps a comparison with other SBOM tools showed.

- **Gradle: every source set's classpath is asked for**, not only main and test (`gradleInitScript`). A `jmh`, `integrationTest` or `testFixtures` source set has its own compile and runtime classpaths; their jars were not on javac's classpath and their packages not in the record. They join the project's test context: code the project does not ship. RxJava's benchmark dependencies (7 of its 35 packages) were missing. The classpath cache format is 11 and `ResolverVersion` is v76, so an index is rebuilt once.
- **`GradleBuildResolution(ctx, root)`** asks a Gradle build for its projects' resolutions outside an index pass and records nothing. For the Gradle build beside a `pom.xml`, where the index takes Maven's classpath. Not run for an untrusted repository.
- **`ReadFixtureBuilds(root, on)`**: the repository's view (`RepositoryDependencies`, `BuildDirs`, `RepositoryDependencyGraph`, `UnlockedManifests`) reads the build files below `fixtures` and `__fixtures__` directories when asked. Off, the default, they are left out and listed by `SkippedBuildDirs`, as before.
- **A second JavaScript lockfile in a directory is named** (`internal/manifest/nodelocks.go`). With `package-lock.json` and `yarn.lock` side by side, one is read; `SkippedBuildDirs` now names the other with what it alone pins. Before, it was dropped without a word.
- **`WalkFilter.Indexed(path)`**: whether the indexer reads a file (not ignored, and of a kind it parses), so a caller can list the files an index of a tree would hold without building one.
- **The build-directory walk is faster.** A directory whose listing shows no build file is not probed name by name. On webpack (111,000 files) one walk went from about 1.3 s to about 0.2 s, and it runs several times per bill of materials.
- **Dependency-graph gaps have a stable order**: by file, then reason. Gaps of one file came out in map order, so two runs could differ.

## v0.69.1 - 2026-12-11

Follow-ups to v0.69.0.

**A lockfile is held to its build file and to itself** (`internal/manifest/lockcheck.go`). A dependency list read from a lockfile was reported as whole in these cases; each is now in `UnlockedManifests` with the file and the reason.
- **A build file names a package its lockfile does not hold**: the lockfile was not regenerated after the build file changed, or does not cover that project (an example below a `uv.lock`, a crate outside the workspace). npm (`package-lock.json`, `npm-shrinkwrap.json`), pnpm, Yarn, Cargo, Composer (a package another replaces or provides counts as held), `uv.lock` and `poetry.lock`. The package is listed as the build file asks for it (`EvidenceDeclared`, `Note` starting `StaleNote`).
- **`package.json` asks for a range other than the one `package-lock.json`, `pnpm-lock.yaml` or `yarn.lock` recorded**: named, with the ranges.
- **A lockfile that cannot be read, or names packages it does not hold** (one cut short reads as a shorter list): `Cargo.lock`, `yarn.lock`, `pnpm-lock.yaml`, `uv.lock` by the packages they name; `package-lock.json`, `composer.lock`, `Pipfile.lock`, `uv.lock`, `poetry.lock` when they do not parse. A `go.mod` that does not parse is named; it gave an empty list. An unreadable `package-lock.json` is no longer described as absent.
- **A package manager that is not read is named** (`unreadBuildFiles`): Ruby, Dart, Elixir, Erlang, Bazel modules, Haskell, Deno, Nix, Zig, R, Perl, .NET tools, by its lockfile where there is one. A directory holding only such a file is a unit of the repository's view.
- **`pyproject.toml`**: a `dependencies` array that closes at the end of a line, or holds several strings on one line, was read past its end (project URLs and group names became packages). A bracket or comma inside a string is part of the string.
- **`Cargo.toml`**: the closing line of a dependency table written over several lines is not a crate.
- Over the 114 repositories of the three corpora: 14 reasons added, each checked against the files. 11 name a package manager that is not read; 3 name a build file below a lockfile that does not cover it (an example project, two end-to-end test projects). None is for a damaged lockfile or a changed range.

- **The projects a CMake file fetches are listed** (`internal/manifest/cmakefetch.go`): `FetchContent_Declare`, `ExternalProject_Add` and CPM.cmake's `CPMAddPackage` in `CMakeLists.txt`, the `.cmake` files beside it and those in `cmake/`. A GitHub repository or release archive is ecosystem `github` (name `owner/repo`); another address is `generic` with a `vcs_url` or `download_url` qualifier. A full commit hash is `EvidenceLocked`; a tag is `EvidenceDeclared` with `Asks`; a branch, no ref, or a variable the file does not set has no version. A `${VAR}` the same file sets to a plain value is replaced. `UnlockedManifests` says what a fetched project fetches in turn is not listed.
- **vcpkg's installed packages are read** (`internal/manifest/vcpkginstalled.go`): `vcpkg_installed/vcpkg/status` beside a `vcpkg.json`, with the paragraphs under `updates/`. Every installed package with its version and port version, `EvidenceObserved`, direct and host marks from `vcpkg.json`, and edges from `Depends`. Written from the format; not yet run against a tree vcpkg itself wrote.
- **A package only a `pom.xml` or Gradle file names is marked dev** when the file needs it for tests only (`<scope>test</scope>`, a `test*` configuration).
- **The Gradle classpath run writes nothing into the repository.** Gradle's project cache (`.gradle`) now goes beside the temporary init script (`--project-cache-dir`). Not on Windows, where Gradle did not start with its project cache there: its default stays. The note for a Gradle failure carries the cause Gradle states under "What went wrong".
- **SwiftPM's `.build` and vcpkg's `vcpkg_installed` are not indexed** unless git tracks a file in them, like `bin`, `dist` and `target`. A Swift project that had been built was indexed with the C and C++ sources of its dependencies' checkouts. `ResolverVersion` bumped: indexes rebuild once.

## v0.69.0 - 2026-12-11

From a 41-project matrix (every supported ecosystem, with and without a lockfile, installed or not), checked against each package manager's own answer.

**A dependency list no longer reads as whole when it is not**
- **A Go module written for Go below 1.17, or one that is not tidy.** Such a `go.mod` names direct requirements only, or lacks modules its imports need; the list was reported as whole with 1 of 26 modules. The Go pass now asks the go command for the build list (`go list -m all`, read-only, no `go.work`) and records it (`.grove/go-modules.json`); dependency answers read it, and the module graph follows it. `vendor/modules.txt` is read the same way. When the go command cannot answer, or the module has neither, `UnlockedManifests` names the `go.mod` with the reason.
- **A Maven or Gradle build below the root that the root's build does not include** (a `pom.xml` that is no module of the root pom; a build in a subdirectory of a repository with none at its root) is asked for its own classpath, at most 6 of them, and its contexts are recorded under its directory. Test fixtures (`src/test`, `src/it`, `resources`, `testdata`) are not builds. Java files there were typed without library types before.
- **A build context the build tool could not resolve is in the classpath record's note.** Gradle configurations that failed were recorded per context with an empty note, so the classpath read as whole.
- **No JDK**: the classpath record is written with the reason and the fix (`NoJDKNote`), not left absent, also when no build tool is installed either and the Java pass does not run.
- **`packages.config`** (older C# projects) is read: every package at one version.

**Read from what is on disk, each package marked with how it is known**
- **JavaScript with no lockfile**: `node_modules/.package-lock.json` (npm 7+), `node_modules/.pnpm/lock.yaml`, or each installed package's own `package.json` resolved as Node resolves it (Yarn 1, older npm), with edges, direct and dev marks. `EvidenceObserved`, note `InstalledNote`. The package.json walk reads only a tree a package manager wrote (`.yarn-integrity`, `.yarn-state.yml`, `.modules.yaml`, or the `_resolved` and `_id` npm before 7 stamps): a `node_modules` directory kept in the repository as a test fixture is not an installed tree.
- **`npm-shrinkwrap.json`** is a lockfile (it wins over `package-lock.json`, as in npm). A workspace member's own dependency is direct.
- **Composer** `vendor/composer/installed.json` (with edges); **SwiftPM** `.build/workspace-state.json`, and the checkouts' own `Package.swift` give Swift's edges, also beside a `Package.resolved`; **CocoaPods** `Pods/Manifest.lock`; **Gradle** `gradle.lockfile`; a **virtual environment's** `Requires-Dist` gives Python's edges when there is no lockfile.
- **pip-compile and `uv pip compile` output is a lockfile** (`EvidenceLocked`); its inputs name the direct packages.
- **With only a build file, the packages it names are listed** (`Resolved.Asks`: the versions it accepts, as written; `Version` only when that is one exact version): `package.json`, `Cargo.toml`, `composer.json`, `pyproject.toml`, `requirements.txt`, `Package.swift`, `Podfile`, `pom.xml`, `build.gradle`. `UnlockedManifests` says, for each build file no lockfile pins, what is listed all the same: read as installed on this machine, or only the packages it names. Not listed: a package the repository itself builds (a module naming its sibling, an example naming the project), a Python requirement a lockfile in a directory above pins, a Maven artifact whose name is a property. Gradle dependencies written on one line (`dependencies { implementation 'g:a:1'; ... }`) are matched.

**API**: `BuildDirs`, `RecordGoModules`, `GoModules`, `InstalledNote`; `Resolved.Asks`.

**ResolverVersion bumped (v74)**: an existing index rebuilds once (the Java classpath of nested builds changes what javac resolves).

## v0.68.1 - 2026-12-10

**Fixes** (from an independent check of the bill-of-materials readers on 22 repositories)
- **A package pnpm installs from a directory of the repository is first-party code.** A `name@file:dir` key of `pnpm-lock.yaml`, and an alias to one (`stream: '@x/dep@file:dir'`), were listed as packages whose version was the directory, and their edges started at a directory joined to the importer twice. They are local packages with no version, named once, and their edges start and end at that directory. On vite: 133 wrong packages and 151 wrong units gone, no package lost.
- **vcpkg feature dependencies are listed.** `features.<name>.dependencies` of `vcpkg.json` (object or array form) are declared by the manifest too; each says which feature needs it. The project naming itself to turn a feature on is not a package.
- **A `pylock.toml` left unread beside another Python lockfile is named** (`SkippedManifestDirs`) when it pins something that lockfile does not, with the first versions it alone pins. Which file is read does not change.
- **Yarn: a dependency the root's `resolutions` forces to another range, and a `portal:` or `link:` directory, are found in the lockfile.** A workspace whose only dependency was forced, and a project whose own `yarn.lock` holds only local directories, were reported as covered by no lockfile, and the directories as dependencies missing from it. The directory is a local package and an edge of the graph.

No ResolverVersion change: these files are read when the bill of materials is written.

## v0.68.0 - 2026-12-10

**Fixes**
- **change-impact keeps an implementation's interface across packages in Go.** Parameter types are compared without their package qualifier (`[]*age.Stanza` and `[]*Stanza`), so a method in another package than its interface keeps it as a super. On age, `RSAIdentity.Unwrap` reached 6 sites (was 4).
- **Calls through a project interface whose method comes from a library interface are recorded.** `type Master io.ReadWriter`, or an interface embedding `io.Reader`, has no member of its own; a call through it is now keyed by the library interface that declares the method and joins the project types that fulfil it. On gotty, `wsWrapper.Write` had no callers; it now has the 8 a VTA call graph finds.
- **A package-level variable's initializer records the project functions it calls or takes as values**, closures included (cobra's `RunE`), and a function reading such a variable records the read. Before, a function called only from a command's `RunE` had no caller. Variables holding no project code record no reads.
- **The unresolved-Gradle-classpath note carries Gradle's own error line.**
- **ResolverVersion bumped (v73)**: an existing index rebuilds once.

**Tests**
- The Gradle fixtures use `file:///C:/...` repository URLs; Windows CI failed since the real Gradle tests landed. `eval/go.sum` has the `toml` entry the edge-accuracy jobs needed.

## v0.67.0 - 2026-12-09

**Fixes**
- **A parallel Gradle build records every project's classpath.** The init script appended each project's classpath to one file; with `org.gradle.parallel=true` the projects' writes interleaved and some were lost, so the recorded classpaths changed from run to run (jadx). Each project now writes its own file. The classpath cache format is 9: a cached classpath is read again once.
- **Maven modules that did not build are reported, not dropped.** A module the Reactor Summary lists as SKIPPED is recorded as failed and collected; a `dependency:collect` goal that fails after printing its header no longer counts as collected; jars a module's classpath names but that were never downloaded are listed from the classpath with a note. A cached classpath adds module entries the merged list lacks. The cache format is 8.
- **Go requirement edges keep `go.mod`'s `// indirect` mark** for the repository's own modules, so an indirect requirement is not reported direct.
- **A Yarn 1 workspace that depends only on its sibling workspaces is not unlocked**, and sibling workspaces are edges of the dependency graph. `.github` is read; other skipped directories that hold build files are listed (`SkippedDir`).
- **ResolverVersion bumped (v65).** Go references outside function bodies, Java JDK field references, the CommonJS binding change, capability constant arguments and their origins, Python cryptography names read, the Gradle dependency edges and the Maven optional-dependency fix change what an index records for unchanged source; an index written before is rebuilt once. (v61 to v64 were never released: from v0.66.0 an index is rebuilt once either way.)
- **A Gradle `includeBuild` that names its own directory, or two builds that include each other, no longer crashes the manifest scan.** The scan followed an included build without remembering where it had been and recursed until the stack overflowed. Each build is now read once.
- **A Maven module whose dependencies do not all resolve still gets a classpath.** When `dependency:list` fails for a module (a sibling module not installed in the local repository), the module's versions are read from `dependency:collect`, which needs the POMs and not the jars. Before, the module had no classpath and its packages were missing. The classpath cache format is 6: a cached classpath is read again once.
- **A Gradle platform or BOM stays a node of the dependency graph.** A module with no artifact (a `platform(...)` dependency) was dropped with its edges, so the packages it brings in had no path from the unit. It is kept and marked as having only a POM.
- **pnpm's package-manager document is not read as the project's lock.** A `pnpm-lock.yaml` whose first YAML document holds `packageManagerDependencies` listed pnpm's own packages as the repository's.
- **Python packages pip installed without a lock are left out when a lockfile exists.** A `.venv` holding more than the lockfile pins (tools installed by hand) added those packages to the repository's view.
- **The C# dependency graph reads each project file once**: 139 s to 3 s on a large C# repository, same output.
- **yarn and pnpm aliases and patches name the real package.** A yarn descriptor was split at its last `@`, so an alias (`"@jest/react-is-18@npm:react-is@^18.3.1"`) became a package named `@jest/react-is-18@npm:react-is`, and a berry `patch:` entry kept the patch descriptor in its name. Descriptors are now split where the name ends; an alias is listed as the package it installs, a patch as its package with a note. A pnpm alias (`version: '@voidzero-dev/vite-plus-core@1.3.0(...)'`) is listed as the real package. Found by comparing with Syft on prettier and koel.
- **A NuGet exact version `[13.6.5]` is read as `13.6.5`**, not left bracketed (and listed as a range).
- **Go references outside function bodies are recorded in full.** A struct field's type (`nonce [chacha20poly1305.NonceSize]byte`), a type parameter's constraint, and a function's receiver, parameters and results now record other modules' functions, values and fields and capability calls and constants, as a package-level initializer does; before, only other modules' type names were recorded there. Found on age, held out from the crypto oracle's development.
- **A CommonJS binding is not a reference.** `const { createHmac: h } = require("crypto")` recorded `createHmac` at the binding, while the shorthand `{ createHmac }` and an ES `import` did not; the call through the binding is the site. A nested pattern (`constants: { RSA_NO_PADDING }`) still reads a member and is recorded.
- **An npm alias is direct.** `"sw": "npm:string-width@^4"` in `package.json` installs `string-width` under `node_modules/sw`; the direct check compared the real name, so the alias was never direct. Lockfile v1 aliases (`"version": "npm:string-width@4.2.3"`) are now read as the real package and version.
- **A `requirements.txt` with `-e .` no longer crashes the manifest scan.** Naming the project's own directory, or two projects installing each other with `-e`, recursed until the stack overflowed (since v0.64.0). The name of a `-e` project is now read from its `pyproject.toml` alone.
- **Java: third-party `javax.*` and `com.sun.*` packages are recorded as external references.** Every `javax.`, `com.sun.`, `sun.`, `jdk.`, `org.w3c.dom` and `org.xml.sax` package was treated as the JDK's, so calls into `javax.inject`, `javax.servlet`, `javax.persistence` or `com.sun.jersey` jars were dropped and a linked repository never found those consumers. The javac resolver now reports whether the declaring type is in a named module (the JDK image); classpath jars and linked sources are in the unnamed module. Only `java.*` is still dropped by name.
- **An existing index rebuilds once** on first open (resolver version change).

**Additions**
- **New lockfile readers**: `bun.lock`; PEP 751 `pylock.toml` (read after `Pipfile.lock`, which wins when both exist); pip-compile `# via` comments as edges; NuGet's restore output (`obj/project.assets.json`) for a project without `packages.lock.json`, with its edges, so such a project is no longer unlocked. vcpkg baseline versions from a local vcpkg checkout; Conan `rrev` and vcpkg `repository_revision` qualifiers.
- **`JavaClasspathUsed` keeps javac's file and error counts** (`AttributedFiles`, `CompileErrors`), so a reader can say when many compile errors left code untyped.

**Additions** (for dependency inventories; nothing an index answers changes)
- **Capability calls record where a non-constant argument comes from.** Beside each compile-time constant, an argument's recorded value can be an origin (`ArgOrigin`, read with `ParseArgOrigin`): a parameter of the calling function, another reference in the same file (the call or name that made the value), or a byte array of a known length; a local assigned in several places records each (`ArgAlternatives`). A method call records the reference that made its receiver (`ExternalRef.RecvLine`, `RecvCol`). Recorded by the Go, Java (javac) and TypeScript passes, and for `golang.org/x/crypto` calls. **`Reader.FileSymbols`** and **`Reader.CallSitesInto`** let a reader follow a parameter to its callers.
- **Python: names read from cryptography modules are recorded**, not only calls: `hashes.SHA256` passed as an argument, `ssl.PROTOCOL_TLSv1_2`, `algorithms.AES`. The modules are the standard library's (`hashlib`, `hmac`, `ssl`, `secrets`) and `cryptography`, PyCryptodome, PyNaCl, pyOpenSSL, bcrypt, argon2, scrypt, ecdsa and rsa. `os.urandom` is a capability call. A plain `import a.b` now resolves `a.b.f()` to module `a.b`, not to the top package.
- **The repository's view reads Swift, Objective-C and C/C++ lockfiles**: `Package.resolved` (formats 1 to 3, beside `Package.swift` or inside an Xcode project or workspace), `Cartfile.resolved`, `Podfile.lock` (a subspec belongs to its pod; with the pods' edges), `conan.lock` (both formats; the old one with edges; without a lock, what the conanfile names) and `vcpkg.json` (a version only where an override states one). `UnlockedManifests` lists a `Package.swift`, `Podfile`, `Cartfile` or conanfile that names packages without its lockfile. The index's own view does not read these files. Package lists checked against Syft on SwiftLint, wikipedia-ios and a 246-pod React Native project: no differences.
- **`RepositoryDependencyGraph`: which package depends on which.** Read from the lockfiles' own edges: npm v1 to v3 (Node's resolution up `node_modules`), pnpm (importers and snapshots, peer suffixes, the package-manager document), yarn classic and berry (with `resolutions` and workspaces), `Cargo.lock`, `composer.lock` (`replace` and `provide`), `packages.lock.json`, `uv.lock` and `poetry.lock` (markers kept as notes); Go from each selected module's `go.mod` in the module cache, never the network. Every package the inventory lists is in the graph: a direct one whose edges are not known gets an edge from its unit and a gap, any other a gap. Checked edge for edge against `npm ls`, `cargo metadata`, `composer show --tree`, `go mod graph` and `uv tree` on 20 lockfiles and Go modules (5 npm, 6 Cargo, 2 Composer, 5 Go, 2 uv): no differences.
- **The Gradle pass records each configuration's resolution.** The init script that prints the classpath also writes the resolved dependency edges and the artifact of each node for `compileClasspath`, `runtimeClasspath`, `testCompileClasspath` and `testRuntimeClasspath` (failed resolutions marked). **`JavaModuleResolutions`** returns them per module with the module's artifacts, so a reader can build the graph Gradle selected; a Maven module carries its classpath (the versions Maven selected) for a reader to join with the POMs. The classpath cache format is 5: a cached classpath is read again once.
- **`RepositoryDependencies` reads every directory.** The index's manifest walk stops at depth 4 and 200 directories; the repository's own view (a bill of materials) has no bound, so a deep or large monorepo's units are not dropped. It also skips test-fixture directories (`fixtures`, `__fixtures__`); the index's walk keeps them, so a unit there still attributes its files' references.
- **`UnlockedManifests`** lists the build files whose dependencies no lockfile pins: a `package.json` no package-lock, pnpm or yarn lock covers (an npm workspace member of an outer lock is covered), a `Cargo.toml` with no `Cargo.lock` at or above it, a `composer.json` requiring packages without `composer.lock`, a C# project without `packages.lock.json`, and a Python project with no poetry, uv or Pipfile lock, or only `requirements.txt`.
- **Kotlin references are typed by the build's classpath** (resolver version v61). A source pass reads each Kotlin file with the class files of its build context's classpath (descriptors and generic signatures, nothing loaded or run) and records every library type the file names and the members reached through values of those types: fields, Kotlin property accessors (`getX`, `isX`, `setX`), overloads by argument count, generic return types (a fluent builder's `withName` returning its type argument), static and wildcard imports, companion objects, scope functions (`apply`, `let`, `with`, ...), `by lazy`, smart casts on `is`/`!is`, the common collection operations and `for` loops over collections, `invoke` and index operators, extension functions and properties in library file facades (keyed `pkg#name`, as declared), and the repository's own classes' declared member types. Measured against kotlinc's bytecode (`grove-eval extref-kotlin`, new): on easy-db-lab (442 files, 69k lines, not used while writing it) precision 0.95, recall 0.90; the Kotlin fixture's recall is 0.95 (was 0.33). Not followed: lambdas over other standard-library generic calls and library DSLs' receiver lambdas. The pass reads 893 files in 0.34 s. Graph markers stay where the pass agrees with them. An existing index rebuilds once.
- **javac compiles each build context against its own classpath.** Before, every file was compiled against one merged classpath, so a module built against codec 2.0 could have its calls recorded against codec 1.0's declarations (a method 2.0 inherits from a base class was recorded on the class itself). Files are now grouped by their context's classpath (Maven module main or test, Gradle project and source set); a test context also reads its own module's main sources. On guava: call candidates unchanged (297,287), 445 compile errors tolerated (was 423), the Java pass 31 s (was 27 s).
- **Maven optional dependencies are on the production classpath.** `dependency:list` prints an optional dependency with ` (optional)` after its file; the scope split read that as part of the file name, so every optional dependency was left off its module's main classpath and production sources compiled without it (commons-compress: xz, asm, zstd-jni and brotli were reported as test-only with no version; their production sites went from 269 to 319 once javac had the jars). Found by `prism deps` on commons-compress.
- **Maven test-scope dependencies no longer reach production sources.** Each module gets a main classpath (compile, provided and system scope) and a test classpath, from `dependency:list` run in the same Maven invocation; source roots come from the pom (`sourceDirectory`, `testSourceDirectory`, build-helper roots). A production file naming a test-only library gets no confident version.
- **External-reference accuracy is measured per language** (`grove-eval extref`, CI job `extref-accuracy`): hand-written fixtures for Go, Java, Kotlin, TypeScript, Python, Rust, PHP and C# score reference-site precision and recall, version attribution accuracy and the unknown-origin share, held by `extref/<fixture>` entries in `eval/baseline.json`. C# recall is 0.33 (several `using`s without restored packages); C# external references are not supported across repositories.
- **More external sites recorded** (resolver version v60): a vendored Go module is analysed with `-mod=vendor`, as the go command does (it was type-checked partially); TypeScript records a value read through an imported binding (a constant, an object); javac records fields another artifact declares (`Codec.LIMIT`). guava: external-ref sites +1.7%, index 57 s to 59 s, database +0.15%.
- **`RefEvidence(key, file)`** says how an external reference was recorded: `resolved` (Go, Java, TypeScript compiler passes) or `import-scoped` (Python, Rust, PHP, C#, and Kotlin sites, whose `jvm:` keys share Java's prefix). **`IndexState.Languages`** lists the languages of the indexed files, so a reader can tell a Kotlin-only repository from one whose Java pass has not run.
- **go.work `replace` directives are honored**: the replacement is the version built, and a directory replacement is local. Notes never carry a machine path: a replacement directory outside the repository is "a local directory outside the repository", and a go.work is named by its place.
- **`ResolvedDependencies`**: the versions each build unit uses, read from `go.mod` (indirect modules included; `replace`; a `go.work` selects the highest version its members require and builds members from their directories) and `package-lock.json` v1 to v3 (every installed copy, with its install path). Each carries how the version is known: declared, locked, observed or unknown.
- **`DependencyOf`**: the dependency and version one reference site builds against: the file's Go module and the longest required module path; the npm copy Node's resolution loads from the file; for Java, the classpath entry or linked source javac took the top-level type from.
- **The Java pass records the classpath it gave javac** (`.grove/java-classpath-used.json`, on every pass, with the reason when empty). `JavaClasspath` reads it with each jar's Maven coordinates (its `pom.properties`, else its place in the Maven or Gradle cache; a jar bundling several artifacts is marked shaded); `JavaOriginOf` finds which entry holds a key's type.
- **`Reader.FileImports`**: each file's imports as written.
- **External references for Rust, Kotlin, PHP and C#**, import-scoped as Python's are: a call through a name the file imported is recorded (`rs:<crate>#<path>`, `jvm:<package>#<Type.member>` for Kotlin, the key space javac uses, `php:<Namespace>#<Class.member>`, `cs:<Namespace>#<Type.member>`). C# records a type named through a namespace `using` only as `Type.Member` and only when the file imports one non-platform namespace. Calls on values, star imports, and Kotlin and PHP import aliases are not recorded. `KeyFor`/`KeysFor` give the same keys on the declaring side (Rust also at the crate root, where libraries re-export). `ResolvedDependencies` adds NuGet (`packages.lock.json`, else `PackageReference` with central versions) and each Composer package's autoload namespaces; `DependencyOf` resolves `rs:`, `php:` and `cs:` keys. An existing index rebuilds once.
- **More lockfiles for `ResolvedDependencies`**: `pnpm-lock.yaml` (v5 to v9, per workspace importer), `yarn.lock` (classic and berry, by the exact range each `package.json` gives; Plug'n'Play noted), `Cargo.lock` (direct from the member's own dependency list), `composer.lock`, and Python's `poetry.lock`, `uv.lock`, `Pipfile.lock`, else `requirements.txt` pins (declared). A virtual environment (`.venv`, `venv`) adds each distribution's import names and flags an installed version that differs from the lock. `DependencyOf` answers `py:` keys: by those import names, else by name, else by a short table of known aliases (`yaml` is PyYAML), saying which.
- **Java classpaths per build context**: each Maven module's classpath (from the reactor's own module list), and each Gradle project's main and test compile classpath, are kept in `.grove/java-classpath-used.json`, with the reason for any that failed. `JavaOriginOf(root, file, key)` takes the referencing file and answers from its own context; a file in no listed module, or a context that failed, is reported as such instead of guessed. The classpath cache is versioned, so existing indexes gather contexts on the next Java pass.
- **The Go pass records the go.work it listed packages with** (`.grove/go-workspace-used.json`; empty when untrusted mode or a failed workspace listing made it run on the module alone). Resolved Go versions follow it: a go.work inside the repository is never followed, and only the root module is built in a workspace.
- The Java classpath cache is invalidated by a `gradle.lockfile` change.
- **C# types named through several namespace usings are recorded.** The C# pass reads the public types of the project's restored NuGet packages from their assemblies' metadata (nothing is loaded or run) and the repository's own type declarations, and records `Type.Member` under the one imported namespace that declares the type. A platform type beside one library namespace (`Console.WriteLine` next to `using Newtonsoft.Json;`) is no longer recorded under the library. Without restored packages the record is as before. Restoring packages later re-runs the C# pass. NuGet dependencies now list the namespaces their assemblies provide, and `DependencyOf` attributes `cs:` keys by them first (`Microsoft.CodeAnalysis.Common` provides `Microsoft.CodeAnalysis.Text`), by package id prefix only when not restored.
- **A Kotlin build with no Java source records its JVM classpath** per Maven module and Gradle project and source set, as the Java pass does, so Kotlin references get the build's versions.
- **A production file naming a type only its project's test classpath holds** gets no version: `DependencyOf` says it is only on the test classpath. Tested against a real Gradle build (main and test compile classpaths, a project whose configuration fails to resolve).
- **Answers keep the versions the index was built against.** Each index records the resolved versions and the go.work it used (`.grove/resolved-at-index.json`); `ResolvedDependencies` answers from that record, and where a lockfile, `go.mod` or workspace says otherwise now, gives the current version in `Current` and says so in the note. A dependency added since is listed with an unknown version until the next index.
- **A package re-exported through another is attributed to the copy that declares it.** The TypeScript pass records the declaring copy's install directory (`external-copy`) when Node's resolution from the calling file would load another copy; `ExternalRef.Declared` carries it and `DependencyOfRef` uses it. Before, a call reaching wrap's nested `left-pad` 1.1.0 through `wrap` was given the top-level 1.3.0.
- **Cryptography references are complete in Go, Java and JavaScript/TypeScript, measured against the compilers** (`grove-eval crypto --repo DIR --lang go|java|ts`). The oracles are `go/packages`, javac with javap's bytecode (plus a source scan for the JDK constants javac inlines, `Cipher.ENCRYPT_MODE`), and the TypeScript checker. On 13 repositories, 3 of them held out until the end (go-jose, pion/dtls, go-spiffe, age, pion/srtp; commons-codec, commons-net, commons-compress and a constants fixture; jose, uuid, paseto and a minimal TypeScript project), 2,223 sites: 0 missing, 0 extra. What it took: Go package-level initializers; JDK fields (`Cipher.DECRYPT_MODE`, `KeyRep.Type.SECRET`; a class literal is not a field); WebCrypto (`crypto`, `Crypto`, `SubtleCrypto`, `CryptoKey`) keyed as `node:crypto`; member reads of Node's modules; repositories with no `tsconfig.json`; files whose only code is an anonymous default export.
- **Capability calls carry their constant arguments** (`capability-arg`, `ExternalRef.Args`): each argument's compile-time value, `""` when not constant (`Cipher.getInstance("AES/GCM/NoPadding")`, `rsa.GenerateKey(rand.Reader, 2048)`). Go folds constants with `go/types`, javac folds literals, constant fields, casts and operators, TypeScript reads literal types and an object literal's `name`. Against the oracles: 793 calls compared, 0 differ.
- **`RepositoryDependencies`**: the versions the repository's build files state now, reading nothing outside it. `ResolvedDependencies` applies a `go.work` above the repository (what the Go pass compiled against) and answers with the versions the index was built with; a bill of materials wants neither.
- **Capability records** (`capability-ref`, `Reader.CapabilityRefs`): calls into an allowlist of standard-library packages whose use is a capability: cryptography, TLS and randomness, process execution, the network, deserialization and reflection, SQL. Go and Java from the compiler; Python import-scoped; TypeScript and JavaScript for Node's modules where `@types/node` is installed. Filesystem calls are not recorded. They are a separate edge type, so `AllExternalRefs`, link bundles and cross-repository matching never see them. The allowlist only decides what is recorded; classifying each call is the reader's. On Prism's own source the index grows 0.5%. An existing index rebuilds once.

**Changes**
- **`Reader.ExternalRefs` with many keys is about ten times faster on large indexes.** The store tested each key as a substring of every record, so each key added a full pass: on grafana (296k reference sites) 70 keys took 1.06 s. Above three keys the reader now reads every record once and filters in memory: 0.11 s. One key is unchanged (about 60 ms there).

## v0.66.0 - 2026-11-28

**Changes**
- **The freshness check before each query is about four times faster on large repositories.** Every file was matched against every ignore rule, splitting the pattern and the path again per rule and calling `path.Match` per segment: 0.73 s of grafana's 1.3 s refresh. Patterns are now split and compiled once; literal names and `*x`, `x*`, `*x*` globs compare as plain strings; anything else still uses `path.Match`. grafana's incremental refresh 1.33 → 0.35 s, so a CLI call there is about 1 s faster. Matching results are unchanged (checked against the previous matcher over 3,000 random rule sets).

**Fixes**
- **SCIP export: names outside ASCII are escaped, and invalid UTF-8 is replaced.** SCIP's simple identifiers are ASCII letters, digits and `_+-$`; a name such as `名前` was written unescaped and its symbol did not parse. A file name or identifier with invalid UTF-8 made the whole index undecodable (protobuf strings must be UTF-8); such bytes are now written as U+FFFD. Both found by a new fuzz target.

- **C++: member definitions outside the class body are part of the change.** `double Circle::area() const { ... }` in a `.cpp` next to its class in a header has no contains edge, so change-impact listed only the header declarations and named the definitions as other code. They now join the declaration and the override family, and a query scoped to the `.cpp` file finds the type declared in the header.
- **change-impact takes `Type::method`.** C++, Rust and PHP spell members with `::`; `lookup` took the native spelling and change-impact said "no method or function named". The member separator becomes a dot; a C++ namespace owner (`ns::Shape::area`) keeps its namespace, and a Rust path owner falls back to its simple name.
- **Rust: integration tests, benches and examples see their package's library.** Cargo links the library into them with no dependency line. A library at the repository root (`src/lib.rs`) has no directory name for `use <package>::*` to resolve, so calls from `tests/*.rs` into it were not linked.

- **An existing index rebuilds once** on first open (resolver version change), so Rust test crates get the new edges.

**Tests**
- Fuzz targets for the symbol-field codec (round trip; corrupt stored values return an error), the ignore matcher (agrees with the previous matcher for any rule set and path), and the SCIP export (any names and paths pass the official SCIP grammar and type checks, `eval/cmd/scip-check`).

## v0.65.0 - 2026-11-28

**Changes**
- **The index is about 60% smaller.** Measured on a fresh index, against v0.64.8: prism 35 → 14 MiB, django 366 → 147 MiB, grafana 915 → 383 MiB.
  - Graph edges are stored with integer endpoints. Each endpoint name is kept once in a dictionary (`edge_nodes`); the edge table (`edges3`, `WITHOUT ROWID`) and its indexes hold integers. Text endpoints of about 70 bytes were repeated in the table, its unique key and the reverse index.
  - Symbol bodies, docstrings and call-site lists are stored deflated when that is smaller. The stored text stays exact.
  - Speed is unchanged on django: cold first query 0.91 s both, change-impact 3.0 s both. Bulk reads scan integers against an in-memory dictionary, and symbol fields are decoded across cores.
- **An existing index rebuilds once** on first open (resolver version change). The old `graph_edges` table is converted, then dropped.
- **An upgraded index is compacted when more than a quarter of it and 8 MB is free.** The floor was 64 MB, which left a small upgraded index at twice its size.
- The post-write edge fingerprint is order-independent (a sum of per-edge hashes), so neither side sorts every edge.

## v0.64.8 - 2026-11-28

**Fixes**
- **SCIP export: enclosing ranges contain their definition.** Each definition's enclosing range was written as `[start, 0, end, 0]`: empty for a one-line function and short of the last line otherwise, so it did not contain the symbol's name, which scip.proto requires (found by Codex in v0.64.7). It now runs from the first non-blank column of the declaration's first line to the end of its last line.
- **SCIP export: overloads have their own symbols.** Same-named methods in one file (Java overloads, a TypeScript getter and setter) shared one SCIP symbol, so the index held duplicate symbol information; they now get SCIP's method disambiguator in source order (`read().`, `read(+1).`). Go's blank identifier `_` gets no symbol. Exports of gin, jackson-databind and hono pass a check against the official SCIP types and symbol grammar (`eval/cmd/scip-check`).
- **The WAL is truncated after a checkpoint.** `wal_autocheckpoint` checkpoints but never shrinks the WAL file, so a long-running process (an MCP server, the graph explorer) kept a WAL as large as the database (52 MB beside 52 MB). `journal_size_limit` now truncates it to 4 MiB when a checkpoint resets it. A process that exits cleanly already removed it.

## v0.64.7 - 2026-11-28

**Features**
- **SCIP export.** `Engine.ExportSCIP` writes the graph as a SCIP index: a document per file, definition occurrences at symbol names with enclosing ranges, references at resolved call, read and write positions and at type names inside the symbols that use a type, and implementation relationships for extends, implements and overrides. Encoded against scip.proto with protowire (no new dependency); round-trips through the decoder that reads rust-analyzer's SCIP. Prism exposes it as `prism export --format scip`.

**Fixes**
- **A class declared in a function body is indexed without the TypeScript checker** (astkit v0.16.11). A test's `describe(() => { class FakeStore extends Store { save() {} } })` was invisible when the checker did not run (no `typescript` installed, plain JavaScript, TypeScript 7, an untrusted repository), so a rename of `Store.save` missed the override.
- **A Go package only external tests import is loaded.** A project package imported by nothing but `package x_test` files (echo v5's `echotest`) was not preloaded before the importer was sealed, so the external test package's import was refused ("not selected for interface loading") and the package read as type-checked partially: Prism's `prism index` exited 3 on a repository that builds. External test imports are preloaded with the rest now.
- **A TypeScript class extending an aliased export is in its base's family.** hono's `hono-base.ts` exports `Hono as HonoBase`, and `hono.ts` declares `class Hono extends HonoBase`. The extends edge was resolved by name, and no symbol is named `HonoBase`, so the edge was missing and every override below `hono.ts`'s `Hono` (a test's `class ExtendedHono extends Hono { basePath() }`) was left out of `HonoBase.basePath`'s family. The TypeScript checker's resolution of a class's or interface's own `extends`/`implements` clause now adds the edge. The resolver version changes, so existing indexes rebuild.
- **A framework-invoked method is not dead code.** `dead-code` reported Spring's package-private `@GetMapping`, `@EventListener` and `@Scheduled` methods as dead: a framework calls them, so no call edge reaches them. Methods annotated as routes, listeners, scheduled jobs, bean and lifecycle hooks (Spring, JAX-RS, Micronaut, ASP.NET attributes, Jackson creators and accessors) are roots now.

## v0.64.6 - 2026-11-27

**Fixes**
- **A Java build with no dependencies resolves.** Maven's `dependency:build-classpath` succeeds and writes an empty classpath for a project with no dependencies, and Gradle writes no file. Both were reported as "Maven classpath not resolvable", so a dependency-free library's index read as degraded and Prism's `prism index` exited 3. A successful run with no entries is now an empty, resolved classpath; a failing run is still a failure.

## v0.64.5 - 2026-11-27

**Fixes**
- **A symlinked file inside the repository is indexed.** The walker keeps a link whose target stays inside the root, but hashing it used `Lstat`, which refused every such link as "not a regular file": a repository's symlinked `README.md` or `CLAUDE.md` was reported as an index failure on every refresh (zod), and Prism warned that the result was incomplete. The target is hashed now; a link to a FIFO or device still fails.

## v0.64.4 - 2026-11-26

**Fixes**
- **A per-platform Go function is not a redeclaration.** Files for another platform (`//go:build !unix`, `_windows.go`) are analysed with the host's files, so their edges are kept, but they were type-checked as one package with the host's: the same function declared once per platform read as "redeclared in this block" and the package as type-checked partially (prism's `handoff_check_unix.go`). Host files are now checked first, and type errors located in files the host build excludes are not the package's errors.
- **A plaintext document's span ends at its last line.** A final newline counted as one more line, so a one-line markdown file spanned 1-2. The extractor version changes, so existing indexes rebuild.

## v0.64.3 - 2026-11-25

**Fixes**
- **A standard-library package only tests import shares the check's packages.** `net/http/httptest` (not in the `go list -export` listing, because no non-test file imports it) loaded through a second importer with its own `net/http`, so `httptest.NewServer(mux)` failed with "`*Mux` does not implement `http.Handler`" and the package read as type-checked partially (chi, prism). One compiler importer now reads all export data and lists a missing path on demand.
- **Directories `go list` skips import project packages.** A directory go ignores (chi's `_examples`) is still type-checked; its imports of project packages were refused ("not selected for interface loading"). They are loaded with the rest now.

## v0.64.2 - 2026-11-25

**Added**
- **`CheckIntegrity`** opens an index read-only, runs SQLite's `integrity_check` and compares the stamped extractor and resolver versions with this build's. Prism's `doctor --integrity` uses it.
- **`WalkFilter`** exposes the indexer's rules for which directories and files it reads (`.gitignore` and `.groveignore` at every level, the built-in skip list, Python environments, sensitive paths). The indexer now uses the same type, so a watcher built on it reacts to exactly the files `Index` reads.

## v0.64.1 - 2026-11-23

**Fixes**
- **The analysed Go package reports its own type errors.** Only imported packages used to say they were type-checked partially; a package whose edit broke it gave edges from a partial check with nothing to say so. Its first type error is now a `type-checked partially` diagnostic (cgo packages excepted). Prism flags such answers.
- The Java external-reference test no longer needs Maven downloads (CI).

## v0.64.0 - 2026-11-23

**Multi-repository support** (used by Prism's linked repositories)
- **External references:** Go, TypeScript, Java and Python record calls, type uses and value references into other modules, npm packages, artifacts and distributions as external references, so a consumer in another repository can be found from the symbol it uses.
- **Build manifests:** go.mod, package.json, Cargo, Python (pyproject, requirements.txt), Maven, Gradle and Composer manifests, including packages below the root, are read for declared packages and requirements.
- **Read-only index reader:** lists every external reference and symbol (for link bundles), the methods implementing another module's interface, and which compiler passes completed.
- **Stamps:** an index records the commit, branch and linked-repository set it was built from; the Go pass re-runs when the workspace it was built against changes, and follows a go.work above the repository.

**Security**
- **Untrusted mode per root:** for a repository the user has not trusted, the repository's own build tools (Maven/Gradle, TypeScript, rust-analyzer build scripts, a pinned Go toolchain) do not run; the Python pass is isolated.
- **FIFOs no longer hang indexing:** the walk skips FIFOs, sockets and devices, and the language sniffer opens regular files only.

**Fixes**
- Go: same-named types in different packages no longer merge; a type used as an interface stays in its family after it gains a method; each package clause type-checks on its own; import edges are per file and skip the imported package's tests; export-data panics are recovered; a clean standalone listing beats a workspace with load errors.
- Parallel first commands open and build the index once; `RemoveIndex` runs under the index lock, and hints name `index --force`.
- rename-plan and missing-implementations take the declaring-file scope.
- A first index says "no native edges yet", not "carried forward"; TypeScript 7 is skipped by name.
- The capability manifest says Java resolves through javac when the project's classpath does.

## v0.63.27 - 2026-11-05

**Fixes**
- **The index folder ignores itself**: `.grove/` now holds a `.gitignore`
  of `*`, so `git add -A` no longer commits the index database. The
  project's own `.gitignore` is not edited, and a `.grove/.gitignore`
  already there is kept.

## v0.63.26 - 2026-11-03

**Fixes (performance)**
- **Python re-export walk is memoized**: a package import names every file
  of the package's directory, and following re-exports recursed into each
  of them for up to three hops with no memo and no deduplication, so the
  work grew as the cube of the directory size. Indexing a 10,000-file
  Python project ran past 500s without finishing; it now finishes in 216s.
  Each step is computed once and each file listed once; the files found
  are unchanged.

## v0.63.25 - 2026-10-21

Index correctness fixes from the 2026-10-20 stack audit.

**Fixes (results)**
- **Unreadable changed files are pruned**: a file whose stat changed but
  whose content can no longer be hashed (over the 10 MiB cap, not a regular
  file, unreadable) kept the symbols of its last readable version, served as
  current. Its stored symbols are now dropped, as for a changed file that
  fails to parse. The error stays in `IndexResult.Errors` and is reported on
  every run until the file indexes. Unreadable directories are unchanged:
  their files are not seen, so their stored state is kept.
- **Compiler inputs are fingerprinted per analyzer**: editing only build
  configuration (`go.mod`/`go.sum`/`go.work`, `tsconfig*.json`,
  `jsconfig*.json`, `package.json`, Maven/Gradle files, `Cargo.toml`/
  `Cargo.lock`, `compile_commands.json`, `*.csproj`/`Directory.Build.props`,
  `composer.json`, Python project files) used to leave the graph resolved
  under the old configuration. These files are now content-hashed (even when
  gitignored); a change gives the analyzer that reads them a full pass and
  drops only that analyzer's resident worker state. A touch without a content
  change is not a change.
- **cgo files in project packages**: a local Go package whose files all
  import `"C"` loaded as an empty package. cgo files are now parsed and
  type-checked with the package (`FakeImportC`), keep positions in the
  user's source, and no longer mark the package as partially checked.
- **Bounded retries for incomplete native analysis**: a no-change index
  returned before giving an analyzer without a completed pass another run,
  so installing a missing compiler had no effect until `--force`. An
  unavailable analyzer is now rechecked after 15s, doubling to at most
  10 min; a pass that ran and failed is retried after 1 min, doubling to at
  most 6 h. The no-change message says which analyzer is pending, why, and
  when the next retry is due.
- **One current native verdict per analyzer**: carried-forward verdict lines
  were re-carried on every run, so one diagnostic grew by two lines per
  index. Each analyzer's last pass that produced edges is now kept in its
  own meta key; the stored verdict is that last good pass once plus this
  run's lines. Line formats are unchanged.

**Dependencies**
- astkit v0.16.10: call columns count characters when multibyte text
  precedes a call, `Engine.Validate` rejects syntax errors, and `.mts`/`.cts`
  are detected as TypeScript. Call-edge scores on gin, cobra, socket.io and
  flask are identical with it.

Entries for v0.62.3 through v0.63.24 are not written up here; see the git
history for those releases.

## v0.62.2 - 2026-10-05

Python receivers that hold objects built elsewhere now resolve. Flask's
`route` goes from 27 callers to 170 (25 files) with this release.

**Fixes (results)**
- **Inherited methods through an aliased base**: flask's public `Blueprint`
  subclasses `Blueprint as SansioBlueprint` (flask/sansio), and `route` lives
  on `Scaffold` above it. The base-class walk matched by name, re-picked the
  public class for its own base, and decided `bp.route` to nothing. Bases now
  resolve in the module they were imported from.
- **pytest fixtures returning a built local**: `app = Flask(...)`, configure,
  `return app` now types the tests' `app` parameter (flask: ~200
  `@app.route` uses).
- **Module variables**: `bp = Blueprint(...)` / `app = Flask(...)` at module
  level type that name in its own module's functions and in modules that
  import it (including `from . import app`).
- **Lazy proxies**: a typed lookup on a class that forwards members through
  `__getattr__` (django's `default_storage`, `admin.site`) no longer drops the
  name-resolved target. django: +1,678 call edges (mostly real proxy
  `__getattr__`/`__getitem__` calls); the 61 it removes are all redirects to a
  better target, none lost.
- **ResolverVersion** bumped (2026-10-05-language-graph-v23): stored indexes
  re-resolve.

## v0.62.1 - 2026-10-05

**Fix (results)**
- **Python decorators are calls** (astkit v0.15.4): a decorator runs when its
  definition is evaluated, in the enclosing scope. `@click.argument("x")` at
  module level is a call from the module's `<top-level>`; `@setupmethod` on a
  method is a call from the class body; a decorator inside a function is a
  call from that function. Decorators were kept only as annotation names, so
  decorator-driven APIs had no call edges. Class symbols now also carry the
  calls in their body (they had none).
  - flask edge accuracy (dynamic oracle): precision 0.8293 -> 0.8544, recall
    0.7039 -> 0.7288; baseline raised to match.
  - click: `argument` callers now span 20 files (was 1); `version_option` 0 -> 7.
- **ExtractorVersion** bumped (2026-10-05.1): stored indexes re-extract so
  the new Python call sites appear without `--force`.

**Known gap:** decorators on instances held in un-annotated module variables
(`@app.route`, `@bp.route`) are recorded but stay unresolved: the module
variable's type is not inferred.

## v0.62.0 - 2026-10-05

Correctness fixes for incremental Java indexing, faster edits for Python
and Java, a fast one-shot re-index, a worker data-race fix, and bounded
worker memory. Every change was checked against a full index on real
repositories (randomized edits through a session: guava, django,
jackson-databind, typeorm, gin byte-identical).

**Fixes (results)**
- **Java scoped runs**: a source root holding module-info.java put the
  scoped javac run into module mode, where classpath packages are not
  visible (guava: 8,194 compile errors vs 430 in a full run) and calls the
  full run resolves were lost. Module descriptors are now hidden from the
  resolver, so both modes compile in the unnamed module.
- **Java dependents**: a declaration change (signature, added, removed or
  renamed member or type) now also re-attributes the packages that import
  or name the changed classes. Before, only the edited package was
  re-attributed and, for example, a caller of a removed overload lost its
  compiler edge. Body-only edits keep the single-package scope.
- **TypeScript worker data race** (v0.61.5+): a request cancelled in flight
  (Close during the background warm-up) could make the worker's reader
  goroutine write to a cleared pipe and panic. Found by a Windows -race
  stress run.

**Speed** (one-line edit in a resident session)
- **Resident javac worker**: one JVM per repository runs the resolver,
  warmed after the first index. guava 3.3s -> 2.7s (javac 1.0s -> 0.4s).
  `GROVE_JAVA_WORKER=0` turns it off.
- **Import suffix index**: Python absolute imports (and the Maven/Gradle
  import fallback) were resolved by scanning every path key per import.
  django 3.0s -> 1.2s.
- **Session start**: bulk symbol/edge loads sort in Go instead of SQLite
  ORDER BY (guava first-query hydration ~1.8s -> ~1.5s).

**One-shot engines** (`Config.OneShot`, for CLI commands that index once):
no resident workers or warm-up, an inline store check, and an index run
with changes diffs against the stored baseline instead of rebuilding every
edge. One-shot edit index: guava 11.8s -> 7.9s, django 17.6s -> 4.5s.

**Worker memory**: resident workers exit after 20 idle minutes
(`GROVE_WORKER_IDLE_MIN`); the TypeScript worker is stopped past 3 GB RSS
(`GROVE_TS_WORKER_MAX_MB`) and that repository falls back to one-shot runs.

**CI**: the TypeScript analyzer tests now run on every OS and fail instead
of skipping when the toolchain is missing.

## v0.61.6 - 2026-10-05

- **Fix**: Engine.Close now waits for its background goroutines (the
  v0.61.5 TypeScript worker warm-up and the deferred store check) before
  closing the store. A query still in flight kept the database locked, so
  the next process or connection to write it could fail with SQLITE_BUSY
  (seen on Windows CI right after a Close).

## v0.61.5 - 2026-10-05

Faster TypeScript/JavaScript edit refresh in a resident session; no change
to results (randomized real-corpus shadows byte-identical to a full index).

- **Resident TypeScript worker**: resident engines (MCP, watch) keep one
  node process per repository that holds parsed files and each project's
  previous program between runs, instead of starting node and rebuilding
  every program per edit. It is warmed in the background after the first
  index, stopped on Close, and any failure falls back to the one-shot
  process. One-shot CLI runs are unchanged. `GROVE_TS_WORKER=0` turns it
  off. Memory: the worker stays resident (typeorm: ~450 MB).
- **Declaration-shape narrowing**: when an edited .ts/.tsx file's
  declaration shape (types including inferred ones, members, signatures,
  imports/exports) is unchanged, only its directory is re-walked instead
  of every importer. typeorm one-line edit: 5.8s -> 1.7-2.1s (TS pass
  4.2s -> ~0.05s).
- Two TS tests that only run with a TypeScript install
  (GROVE_TEST_TYPESCRIPT_ROOT) asserted a diagnostic that has since gained
  a timing suffix; fixed.

## v0.61.4 - 2026-10-05

Faster edit refresh for Python in a resident session; no change to
results (randomized real-corpus shadows byte-identical to a full index).

- **Body-only edits** no longer re-resolve every importer. A changed
  function whose declaration, header and self./this. member writes are
  unchanged only re-resolves its own calls. Constructors, __init__ and
  fixtures keep the full path. django one-line edit: 6.4s -> 3.0s
  (re-resolved symbols 11,033 -> 1,203).
- **Python import bindings** no longer make every symbol below an
  inserted line look changed (their line is dropped from identity keys).
- **TypeScript**: an object literal checked against a union type now
  resolves its properties to the same member in scoped and full runs
  (first declaring member by file and line).
- Fixed a flaky test of the deferred store check.

## v0.61.3 - 2026-10-04

Incremental re-indexing now produces exactly what a full index produces, and
an edit in a resident session (MCP) refreshes faster. Every change was
checked on real repos: edits applied through a session leave the store
byte-identical to a cold index of the same tree (guava, django,
jackson-databind, gin, typeorm).

**Fixes (results)** — all present since incremental re-indexing:
- **Template and implicit super() edges**: the framework builder
  (template -> model edges) and the Java/C# implicit super-constructor
  builder never re-ran on an edit. An edit dropped the implicit super() edge
  of every re-resolved constructor, and every template edge. They are now
  regenerated over the whole repo on each edit (~0.01s). guava lost 2-4
  edges per edit; django lost 521 over three edits.
- **Dependency imports**: carrying compiler edges forward dropped any
  endpoint that was not an indexed file, including imports the compiler
  resolved into node_modules, which a full index keeps. typeorm lost 17
  per edit.
- **TypeScript**: a reference to a symbol declared in several files (a
  property of a union type) resolved to whichever declaration the
  compiler created first, which depends on the files it checked. A scoped
  incremental check and a full one could pick different targets. Such
  declarations are now chosen by file and position.

**Speed** (one-line edit in a resident session, 3s between edits):
guava 5.5s -> 3.3s, django 7.6s -> 5.8s.
- The post-write store fingerprint check (a full read of the edges table)
  runs in the background after the refresh returns, always before the next
  index or close. A mismatch still heals through the full diff, is reported
  on the next result, and is logged under GROVE_TIMING.
- Symbols of unchanged files and stored compiler edges are taken from the
  resident graph instead of being read back from SQLite (guarded by blob
  SHAs and row counts; any mismatch reads the store).

## v0.61.2 - 2026-09-28

Faster re-indexing after an edit; no change to results (every change below
was checked incremental-index == full-index, edge for edge, on real repos).

- **Store**: the per-file native-edge deletes of an incremental write used
  idx_edge_source and scanned every native edge once per file. They now use
  the node range index (plan pinned by a test). guava edit refresh via MCP:
  31-33s -> 7.6s.
- **TypeScript**: an incremental run walks only the changed files'
  directories and their importers', and skips programs holding none of
  them; parsed sources are shared across a run's programs (keyed by
  parse-relevant settings). hono edit: 7.3s -> 1.8s.
- **Python**: an incremental run parses only the changed directories (the
  pass is per file); runs that add or remove files run in full (new
  FileSetChanged signal); module lookups memoized. django edit: Python pass
  3.8s -> 0.14s, refresh 9.7s -> 6.1s.
- **Carry-forward fix**: file-level native edges of files with no symbols
  (an __init__.py that only imports) were dropped from every partial run.
- Native analyzers report their own duration and mode; the TS pass reports
  program-build and reference-walk time; GROVE_TIMING covers the splice
  write and graph install.

## v0.61.1 - 2026-09-28

- **TypeScript**: files no tsconfig includes get an inferred project (the
  nearest config's options, as tsserver does) instead of no compiler pass;
  analysis forces noEmit (which also makes allowImportingTsExtensions
  legal); a script-runner config (allowImportingTsExtensions under
  Node16/NodeNext, run by tsx or bun) resolves like the runner. hono
  benchmarks: router.match now resolves; wide audit Router.match recall
  0.95 -> 1.0.
- **Python**: an override whose annotations narrow the base's stays in the
  rename family (no overloading in Python; werkzeug UUIDConverter.to_url).
  Calls on container elements (astkit v0.15.2 keeps the receiver) bind
  through the container's annotation, dict[str, BaseConverter] dispatching
  to BaseConverter and its overrides. werkzeug to_url recall 0.64 -> 0.91;
  Python wide audit 0.951 -> 0.980; flask edge recall 0.716 -> 0.729.
- **ExtractorVersion** bumped: v0.61.0 changed TypeScript extraction
  without a bump, so upgraded indexes kept stale symbols until files
  changed. The next index re-extracts every file once.
- Go analyzer prints each partial-type-check diagnostic once.

## v0.61.0 - 2026-09-28

Compiler-backed analysis runs for real on a developer machine, and runs to
completion once per index.

- **Go**: release binaries had the CI runner's GOROOT baked in, so go/types
  could not find the standard library and skipped every package importing
  it (gin: 11 packages). GOROOT now comes from the local `go env`. A project
  package with a type error (typically one missing third-party module) is
  kept, partially checked, instead of dropped with everything above it; the
  diagnostic says so. gin: native calls 2366 -> 3966.
- **TypeScript**: the compiler pass is no longer killed at a 5s budget. The
  first index (and any index after a pass that never finished) runs every
  analyzer to completion, capped at 30 minutes; the `native-complete` meta
  records which ones have a full baseline. The checker now also reports
  property reads/writes, object-literal keys typed by their contextual type,
  and indexed-access types, attributed to the declaring member, and calls
  from module top level. Test callbacks (`describe(() => { ... })`) are
  walked, overload signatures join their implementation, `.mts`/`.cts` are
  TypeScript, and inherited methods resolve through aliased imported base
  classes.
- **Java**: a javac resolver (single-file Java program, JDK 11+) attributes
  every call, constructor call, method reference, and field read/write to
  its exact declaration, with the Maven test classpath when resolvable.
  Compile errors are tolerated. The JDK is found via JAVA_HOME, PATH,
  macOS java_home, then Homebrew's keg-only openjdk; the macOS /usr/bin
  stubs are never probed (they can block on an install prompt). A JDK alone
  enables the pass; a pom.xml is no longer required. jackson-databind:
  32,268 call and 22,393 field-reference edges in 60s.
- Compiler-resolved calls now supersede name-narrowed guesses in Java as in
  Go. Change-impact counts compiler-resolved reads/writes of a method (a
  TS function-valued property implementing an interface method) as sites.
- **Go dependencies load from compiler export data** (`go list -e -deps
  -export`). The default importer looked packages up GOPATH-style and never
  found a module dependency, so every package importing one was
  type-checked partially even with the module cache full. A syntax error
  mid-edit no longer drops the whole package: go/types checks the
  declarations the parser could read.
- **TypeScript resolver output**: stderr was merged into the JSON payload
  and anything printed to stdout broke decoding (zod: the compiler pass
  failed silently). stderr is now separate and the payload follows a
  sentinel.
- **Incremental compiler runs**: an index after an edit re-attributes only
  the edited Java packages (Go already scoped to affected packages).
  Stored compiler edges from unchanged files into an edited file used to be
  deleted with the file's old rows (symbol IDs embed the blob SHA); they
  are now restored and remapped to the new IDs by file, kind, qualified
  name and, for overloads, signature. guava: an edit re-checks 52 files in
  ~1s and the result equals a full index edge for edge.
- **Java full runs**: source roots that redefine the same classes (guava's
  guava/ and android/guava/) are attributed in separate batches;
  `module-info.java` is left out so javac stays in classpath mode (it made
  every classpath package "not visible"); Maven runs fail-at-end with
  appended output so one unresolvable module no longer strips every
  module's classpath; Gradle projects get their classpath from an init
  script (wrapper or gradle, trying each installed JDK); build tools are
  not run in untrusted mode. The classpath is cached per build-file hash.
  guava: compile errors 29,660 -> 433, resolved calls 58k -> 91k;
  jackson-databind: 21,821 -> 11 errors.
- **Java text pass**: anonymous classes (`<anonymous@L:C>`) no longer
  trigger a regex scan of every method body; guava's native phase went
  from 513s to 12s with identical output.
- **Oracle fix (eval)**: the javac+javap oracle dropped every call to an
  inherited method, because bytecode names the receiver's static type and
  the oracle looked only there. It now resolves up the superclass chain,
  then superinterfaces, as the JVM does. Truth regenerated at the same pins:
  commons-lang +139 edges, commons-io +284, none removed.

Edge accuracy (all gates pass): commons-lang P 0.9620 R 0.9807, commons-io
P 0.9303 R 0.9776 (new truth; baselines raised), gin P 0.9599 R 0.9735,
cobra P 0.9834 R 0.9870, flask P 0.8522 R 0.7164, socket.io P 0.9156
R 0.9917, express P 0.8400 R 1.0, p-queue P 0.9592 R 1.0.

## v0.60.2 - 2026-09-27

Python call edges: an unannotated pytest test parameter takes the type of the
fixture that fills it (same module, else nearest conftest.py); unannotated
parameters no longer read as a type named after the parameter, so overrides
with unannotated signatures stay in change-impact families; a receiver call
binds only methods whose parameters can take its argument count (calls that
unpack, and decorated defs, keep every candidate). click Command.invoke:
280 -> 6 callers. Edge accuracy: flask P 0.8522 R 0.7164; gin, cobra within
baseline.

## v0.60.1 - 2026-09-27

Go call edges drop guesses the type checker rules out. A method call on the
result of a function the index does not hold (runtime.FuncForPC(pc).Name())
no longer binds a same-name local method; a conversion T(v).M() binds T's
method. A Go implements edge needs every interface method present in the
type's method set, so a type embedding a field from an unloaded package no
longer "implements" arbitrary interfaces. When the type checker resolves a
call, name-narrowed guesses for the same callee name from the same caller
are dropped unless they share its qualified name (build-tag twins) or
implement the interface the call dispatched through. Edge accuracy: gin
precision 0.9522 -> 0.9573 at unchanged recall; cobra unchanged.

## v0.60.0 - 2026-09-26

Change-impact gets new outputs, found by reviewing benchmark tasks both agents
failed:

- A "related" group: other callers, in the same type or file, of the
  functions the target calls ("sites that reach the same effect"), plus
  sibling implementations that lack a call their peers share (`peer-lacks` /
  `target-lacks`). It is capped at 8 lines, labelled as not part of the
  change set, and never enters Sites() or relaySites. jackson-databind pr6061:
  `writeEmbeddedObject:541` is now named. pr5977:
  `ObjectArraySerializer.createContextual` is flagged as the one container
  serializer that doesn't call `_hasDynamicTypingOverride`.
- TS/JS re-exports (`export { _gte as gte }`) count as reference sites, found
  by module path. TS value and type declarations that share a name
  (`$ZodCheckGreaterThan` interface and const) are both anchors.

No edge construction changed. go-ssa-vta edge accuracy: gin P 0.9522 /
R 0.9505, cobra P 0.9828 / R 0.9518 (identical to v0.59.1). ci_invariants
all held. go test green on macOS and Linux.

## v0.59.1 - 2026-09-26

Fixes a v0.59.0 regression caught by the Edge accuracy CI (go-ssa-vta, gin):
call-edge recall fell from 0.9452 to 0.9346. v0.59.0 indexed Go interface
methods as ordinary methods, which made them call targets, so calls through an
interface resolved to the contract instead of the concrete implementations.
They are now declarations, the same as TS interface members (astkit v0.15.1).
They stay indexed for lookup and change-impact but are excluded from call
resolution. Measured locally with the CI oracle: gin 565 edges, P 0.9522,
R 0.9505, and cobra 522 edges, P 0.9828, R 0.9518, both identical to v0.58.3.

## v0.59.0 - 2026-09-26

The index now contains the declarations each "precise" language was missing,
and graph edges stay deterministic. Found by a declaration-coverage test
(internal/parser/declaration_coverage_test.go, keyed to the capability
manifest) and a four-way gap sweep of real agent transcripts, declaration
kinds, lookup name forms and operations on the new kinds.

- New symbols (astkit v0.15.0):
  - Go struct fields, grouped/multi-name vars and consts, interface methods,
    type aliases.
  - C/C++ members, file-scope vars, enum constants, nested types, `using` and
    class typedefs.
  - Python module globals and `__init__` attributes.
  - PHP properties, consts, enum cases, promoted properties, `define()`.
  - JS/TS module values, enum and interface members, constructor parameter
    fields, CommonJS and default exports, `this.x`.
  - Rust enum variants, `macro_rules!`, associated items, unions.
  - C#/ObjC/Java/Kotlin/Swift enum members, records, events, operators,
    protocols, aliases.
- New data-like kinds add no uses-type edges (`declarationOnlySymbol`), so
  existing graphs keep their edges. Edge diffs before and after were
  explained per repo on gin, jansson, typeorm, express, flask, django,
  php-semver, flysystem, laravel, nlohmann/json, fmt, walkdir,
  Newtonsoft.Json, SwiftyJSON, SBJson and moshi.
- C++: a trailing `}  // namespace foo` no longer doubles qualified names.
  Namespace/specifier macros (nlohmann, fmt) no longer collapse a file into
  one pseudo-symbol. The regex fallback no longer makes symbols out of
  comments ("Copyright", `int`). C++ names always use `::`.
- Member change-impact: fields, properties, variables and constants now return
  their read, write and initializer sites (parser.MemberOccurrences). Sites
  with receiver or type evidence are confirmed; name-only matches are listed
  as ambiguous. On 13 ground-truth targets across Go, Java, C, TS, PHP and
  Python, recall went from 1 site per target to 100% at 100% precision.
  rename-plan counts and the declaration edit are fixed.
- Determinism: PHP `new X` narrowing and two import scans no longer depend on
  Go map order. Laravel had 263-345 edges changing between runs of the same
  binary; three cold indexes are now identical.
- Symbol-scope search accepts `**` globs.

Known limits: a C++ `#else` branch can lose a few call sites when the
`#if`-only re-parse wins; ES5 constructor functions and anonymous
`module.exports = class {}` are not indexed. Full release gate: go test
./... green and ci_invariants all held.

## v0.58.2 - 2026-09-22

`grove doctor`'s capability manifest was missing COBOL and JCL entries even
though both have been fully registered, working astkit strategies since
v0.13.0 -- a user report ("doctor doesn't say it supports COBOL") surfaced
both this gap and a stale README line pointing at a nonexistent `grove
capabilities` command (the real command has always been `grove doctor`; the
capabilities field is one part of its JSON output). Added both languages to
the manifest as structural/heuristic (no grammar, no published accuracy
oracle yet, unlike the ten CI-gated languages). Docs-and-metadata only; no
parser, graph, or resolution code changed. Full release gate (go test ./...,
ci_invariants against a workspace-built candidate) green.

## v0.58.1 - 2026-09-19

Fixed v0.58.0's own bug the same day. Typing a bare `this` argument against
the enclosing class was meant for constructor overloads
(`new WildcardFileFilter(this)`) but applied to every call: on an ordinary
method, `ser.serialize(null, gen, this)` lost the valid overload because the
lightweight overload matcher checks argument-type equality, not
assignability, and `this` (`Provider`) isn't equal to a parameter typed
`SerializerProvider` even though it satisfies it. The fix now types `this`
only when a constructor is among the call's candidates. commons-lang
recovers exactly to its first-corpus baseline (R 0.9509 → 0.9517); the other
19 corpora are unchanged. Resolver `v22`.

## v0.58.0 - 2026-09-19

Java bare-call overload fan-out (commons-io P 0.876 → 0.894; commons-lang
unaffected). A bare call unresolved on the caller's own class or its
resolvable ancestors now drops rather than falls through to same-package
name matching — but only when the caller's own class extends a base Grove
cannot resolve in-repo, the positive signal that distinguishes
`IORandomAccessFile extends java.io.RandomAccessFile`'s bare `write(...)`
(really `RandomAccessFile.write`, wrongly fanning into every same-arity
`IOUtils`/`FileUtils`/`FilesUncheck` overload sharing the package) from
`StrSubstitutor`'s `new StrBuilder(n).append(x)` (chained onto a
constructor, also arrives bare, but `StrSubstitutor` has no unresolved
superclass, and the import-scoped fallback keeps resolving it correctly).
`this` as a constructor argument (`new WildcardFileFilter(this)`) now types
as the enclosing class (astkit v0.14.4: a keyword node, not an identifier
node, in every grammar). Resolver `v21`, extractor `2026-09-19.12`.

## v0.57.0 - 2026-09-19

C preprocessor call-through (cJSON R 0.646 → 0.999 at P 0.998; jansson R
0.925 → 0.984). Every in-repo `#define` is now a `macro` symbol (astkit
v0.14.3) carrying its body's calls and its parameter list; at an invocation
the graph layer expands those calls with the arguments substituted for the
parameters, transitively through nested macros and every conditional
definition of a name, and a body call whose callee is a parameter calls the
argument — so `RUN_TEST(f)` reaches both `UnityDefaultTestRun` and `f`, and
`json_object_foreach` reaches its iterator functions. Two C extraction holes
found on the way: declarations inside an `extern "C" {` block opened under
`#ifdef __cplusplus` were invisible (the grammar hands the rest of the header
to the block), and a calling-convention macro between return type and name
(`int CJSON_CDECL main(void)`) lost the function's body. Both are fixed.
Resolver `v20`, extractor `2026-09-19.11`.

## v0.56.0 - 2026-09-19

A second, untuned accuracy corpus per language (cobra, commons-io, cJSON, fd,
p-queue, Files, CocoaLumberjack, league/csv), each pinned and gated, as the
overfitting check on rules tuned against one repository. They found and
this release fixes: the Java oracle silently dropped every method with a
`throws` clause and charged its calls to the previous method (commons-lang's
snapshot is re-pinned — recall 0.920 → 0.952 on an unchanged build); Java
and C# constructors without `super(...)` now call the superclass's
parameterless constructor, with nested helper types resolved from the
constructor's own file; Cargo `tests/`, `benches/` and `examples/` files
form crates (fd R 0.73 → 0.91); Swift resolves `typealias` constructions,
types receivers from the enclosing type's or protocol's properties, and
reaches in-repo extensions of external types (Files R 0.53 → 0.92); the
Objective-C oracle handles `include/<Module>/` header layouts. Remaining
second-corpus gaps are documented: C function-like macros (cJSON R 0.65),
Java overload fan-out, Objective-C property reads, and JavaScript
object-literal modules.

## v0.55.0 - 2026-09-19

C# precision (Newtonsoft.Json: P 0.901 → 0.935, R 0.947). Resolution now
follows C#'s simple-name lookup order — the caller's own type, its
namespace, then enclosing and `using` namespaces — so `new Person()` binds
the imported class (and binds nothing when that class has only an implicit
constructor), a class no visible namespace declares is the runtime's, and a
receiver-less call reaches only the caller's own type chain, same-file
functions or an in-repo extension method. Explicit interface implementations
are never direct targets. A qualifier that is an indexed type without the
member (nor any base) is the runtime's member. astkit v0.14.2 types literal,
cast, `predefined_type` and element-access receivers (indexers are symbols;
`o["x"].Children()` resolves through `JObject`'s indexer), classifies
verbatim and interpolated strings, and reads `using` directives under a
file-level `#if` — every newtonsoft async test file previously indexed with
no imports. Requires astkit v0.14.2.

## v0.54.0 - 2026-09-19

PHP accuracy baseline re-pinned. The Xdebug oracle's snapshot for PHP-Parser
is regenerated with the lexical closure attribution introduced in v0.51.0
(a closure's calls belong to the function that defines it, as Grove
records, not the frame that invokes it). Against the corrected truth the
unchanged Grove build scores P 0.914 / R 0.647 (was 0.832 / 0.601); the
CI gate moves with it. Remaining misses are dynamic-name dispatch and
reflection the static graph cannot express.

## v0.53.0 - 2026-09-19

Resolve-phase memory. Files of whole-repo-scope languages (C#, PHP, C/C++,
Swift, Objective-C) and files within a Rust crate each materialized their
own copy of the visible-file set — O(files²), 25,849² map entries on the
C# monorepo behind the v0.52.0 field report and 37% of the heap even on a
971-file repository. Every such file now shares one set per repository (or
per crate). C# type-fragment lookup no longer copies a class body per call
site. On a synthetic 4,800-file / 848k-edge C# corpus: peak heap 3.99 GB →
1.3 GB, max RSS 4.45 → 2.24 GB, wall 78 → 57 s; every accuracy corpus
scores byte-identically. `cmd/memprobe` reproduces the measurement.

## v0.52.0 - 2026-09-19

Operability for large repositories, from a production field report. `grove
status` now reports the index run's `phase`, a monotonic `progress` counter
(symbols resolved during edge construction, the phase where the counts used
to freeze for minutes), `indexStarted`/`indexFinished`, and the per-analyzer
`native` verdict of the run that built the stored edges — all persisted in
the database, so a supervisor polling status or a consumer reading `grove.db`
later can tell a busy index from a wedged one and a Roslyn-resolved index
from a grammar-only one. `grove index --vacuum` compacts the database after
the write; `--min-confidence` drops edges below a persisted floor. The README
documents what each native analyzer needs on disk and measured sizing
(peak memory, database size, edge row counts). The release adds a fully
static linux/amd64 musl binary for images whose glibc predates 2.34.

## v0.51.0 - 2026-09-19

Swift, Kotlin and Objective-C are now measured languages: each scores against
a compiler oracle on a pinned corpus and is gated in CI's baseline. Swift
(SwiftyJSON, SourceKit index) P 0.936 / R 1.000; Kotlin (turtle, kotlinc +
javap) P 1.000 / R 0.988; Objective-C (SBJson, clang AST) P 1.000 / R 0.991.
Kotlin resolution narrows overloads by declared parameter type, types
receivers from parameters, locals and class properties, resolves extension
functions, call-result receivers and constructor delegation, and desugars
`in`/`+` operators; Objective-C types receivers from ivars and properties,
walks `super` through the superclass chain, treats `id`/protocol receivers
as dynamic, and types `[[Type alloc] init]` results.

Existing languages: TypeScript inherited-member lookup resolves a base class
through the subclass file's imports (socket.io P 0.898 → 0.903); Rust bare
calls never bind methods, and const-slice elements, enum-variant patterns
and tuple-struct fields type their receivers (ripgrep P 0.930 / R 0.895 →
0.936 / 0.905); C's jansson corpus is re-pinned against a new clang-AST
oracle after scip-clang was found to omit plain call occurrences (P 0.877 →
0.999). The PHP oracle now attributes closure bodies to the function that
defines them (php-parser's snapshot awaits regeneration). C# record base
lists with constructor arguments parse; `.h` files are content-sniffed for
Objective-C; the eval harness re-indexes unconditionally.

Requires astkit v0.14.1.

## v0.50.0 - 2026-09-19

Swift, Kotlin and Objective-C parsing and graph support (astkit v0.13.0):
symbols, imports, call sites, inheritance/conformance edges, local-type
inference and change-impact for all three. Java multi-declarator field
receivers resolve; overload narrowing, chained-call receivers and C phantom
symbols are corrected; stale graph indexes refresh once under the new
extractor and resolver stamps.

## v0.49.0 - 2026-09-12

Java call resolution now preserves overload identity through dynamic dispatch,
infers uninitialized locals and nested-class fields, recognizes indexed
receivers in fluent chains, and applies known external call-result types when
narrowing overloads. Python resolution now recovers bounded dynamic member
families through same-name callable aliases, registry-sourced receivers, and
one additional import hop while retaining heuristic evidence and fanout caps.

These changes restore the Jackson `JsonNode.get(int)` and
`SettableBeanProperty.set` ceilings and Django `quote_name` coverage. The full
unit and race suites, vet, all nine edge-accuracy corpora, and Prism's complete
release invariant suite pass.

## v0.48.0 - 2026-09-11

Grove now builds and evaluates against astkit v0.11.0, incorporating improved
COBOL copybook, continuation, span, and PERFORM-range metadata; JCL symbolic
execution and INCLUDE resolution; and explicit C prototype annotations. The
full unit and race suites, vet, Prism verification, and all nine edge-accuracy
corpora pass unchanged against the updated extractor.

## v0.47.0 - 2026-09-11

Graph resolution is now scoped by language family, and ambiguous cross-language
change-impact, missing-implementation, and rename requests fail closed until the
caller supplies a file-qualified identity. Call resolution gains arity-aware
dispatch, inherited-method and local-type recovery across supported languages,
top-level JavaScript coverage, TypeScript project-reference discovery, and
correct handling for nested Python callables and imports.

Indexing now serializes concurrent writers, recovers safely from incomplete
zero-edge stores, rejects foreign-root MCP indexing, and rebuilds persisted
graphs under new extractor and resolver stamps. Mainframe impact, lineage,
rename, and dead-code analysis now cover COBOL/JCL containment and data-flow
relationships. The nine-corpus edge-accuracy suite, full unit suite, race
detector, vet, and staged-diff checks pass for this release.

## v0.45.0 - 2026-09-10

Graph correctness across all supported language backends. Shared hierarchy
resolution now handles interfaces, multiple and generic bases, Java
`implements`, C++ inheritance and namespaces, Rust traits and supertraits,
modern C# declarations, and PHP multi-trait/interface forms. Go native
resolution covers exact import paths, aliases, explicit generic calls, and
generic interface dispatch; Python covers relative/module aliases, annotation-
only locals, parenthesized `with`, directory-local class attributes, and C3
method resolution. JavaScript/TypeScript adds CommonJS and dynamic-import
edges, implementation-line selection for overloads, callable arrow fields,
and multi-segment constructor types.

C++ type-use analysis now ignores comments, understands smart pointers, keeps
namespace-qualified identities distinct, and honors file-scope `using
namespace`, namespace aliases, and `using ns::Type` declarations. Existing
indexes rebuild through new extractor and resolver stamps. Regression coverage
exercises every reproducible defect from the 2026-09-10 language graph review.

## v0.44.1 - 2026-09-10

Java chained-call resolution now binds an inner call only when its owner is
the caller's class hierarchy or an explicitly named type at the call site.
This removes name-only matches such as `List.stream()` being attributed to an
unrelated in-repo `Streams.stream()` while preserving concrete factory and
singleton chains. On the pinned Commons Lang oracle, precision improves from
0.8478 to 0.8653, recall from 0.9039 to 0.9047, and F1 from 0.8750 to 0.8846.

## v0.44.0 - 2026-09-10

Graph correctness: imported and historical change-impact resolution is now
binding-aware. Python preserves generic receiver types, import aliases, lexical
import ownership, and the distinction between member calls and free functions;
JavaScript and TypeScript preserve named, namespace, default, and type-only
aliases; Go package aliases disambiguate same-named functions across packages.
File-scoped free-function queries and methods whose receiver is declared in a
different Go file now resolve to the intended contract instead of same-name
decoys. Unresolved dynamic Python dispatch is reported as heuristic rather than
high-confidence evidence.

The public in-memory `PreviewChangeImpacts` API builds isolated base-source
overlays without mutating the worktree or live index. Extractor and resolver
version stamps force upgraded indexes to rebuild stale graph edges, including
obsolete Python-native name-only calls. Regression coverage includes real
parser fixtures for Python, JavaScript/TypeScript, and Go import bindings,
persisted-index upgrades, overlay isolation, and incremental/full graph
equivalence.

Windows native Go analysis now preserves `%LocalAppData%` in its hardened
subprocess environment so `go list` can locate the build cache. Failed
`go list` diagnostics retain stderr instead of reporting only an exit code.

## v0.43.3 - 2026-09-08

Python: type-use edges now cover modern annotations and resolve them to the
correct symbol. PEP 604 unions, parameterized generics, and quoted forward
references are traversed instead of dropping their contained types. Repeated
method names in one file are attributed by source span, and annotations that
refer to locally imported or re-exported types resolve across files without
binding third-party imports to unrelated local declarations. On the pinned
urllib3 benchmark source, change-impact for `ProxyConfig` improves from its
declaration alone to the declaration plus all eight annotated function and
method sites across five additional files.

## v0.43.2 - 2026-09-06

Go: interface contracts resolve through method sets, across packages.
The native pass type-checks sibling packages from source
(`goProjectImporter`; `importer.Default` could not load an unbuilt
package in the same module, so cross-package interface information was
dropped and change-impact on an imported interface method failed
outright). Interface methods become `<iface>#method` contract nodes:
`contains` from the interface, `implements`/`overrides` from every local
type whose method set satisfies it (`types.Implements` on `*T`, so
promotion and embedding are handled), and `calls` from each call through
an interface-typed receiver to the contract node and to every local
implementation (`ReasonMethodSet`, native evidence). Interfaces with
type parameters are skipped (design question, not narrowed unsafely).
Signatures containing Invalid after a best-effort check never count as
compatible. Cross-package change-impact on an imported Go interface goes
from a hard failure to the exact site set; wrong-signature decoys are
excluded. gin P .9339 -> .9406, R .9488 -> .9505; indexing cost neutral
(0.601s -> 0.598s over six alternating trials).

## v0.43.1 - 2026-09-05

Java: chained call-result receivers resolve outside the caller's import
scope. `javaCallResultTypes` now returns the SET of an overloaded call's
return types instead of requiring all overloads to agree (previously any
disagreement dropped the type entirely); `javaMethodsOfTypes` looks up the
callee on those types without the import-scope filter — a call-result
receiver's type is never required to be imported by the calling file
(`ConfigManager.getProtocol(url).getTriple()` names `ConfigManager` and
`TripleConfig` but never `ProtocolConfig`). Found via a wide-bed autopsy:
`ProtocolConfig.getTriple` had 0 resolved callers against 4 real call
sites. commons-lang P .8466 -> .8478, R .8927 -> .9039.

## v0.43.0 - 2026-09-05

Engine-ceiling program, measured against compiler/runtime oracles
(`eval/baseline.json` floors raised; P/R before -> after):
commons-lang .697/.891 -> .856/.896, newtonsoft .672/.702 -> .849/.816,
flask .830/.646 -> .829/.704, socket.io .849/.963 -> .898/.975,
ripgrep .851/.597 -> .899/.896, php-parser .770/.536 -> .825/.571,
jansson .879/.564 -> .876/.867.

- Java: overload resolution by argument types — primitive arrays never
  bind `T[]`/`Object[]`, exact-type overloads beat boxing/wildcard
  siblings per declaring type, varargs element binding, shape rules
  (array vs Collection, lambda vs primitive), boxing pairs, class field
  types and a JDK return-type table as argument evidence; declaration
  parsing skips leading annotations/Javadoc; cast, array-element and
  `X.class` receivers are qualified; `super.` receivers reach the call.
- C#: base-class parsing (previously absent), `base.`/`this.` receivers
  reach the call, argument-type overload narrowing with BCL alias
  folding, `params`, extension-method receivers, subtype assignability,
  literal conversion ranking, enum-member typing, nested-`new` markers,
  preprocessor-split files re-parsed with `#else` branches blanked.
- Python: `with` items -> `__enter__`/`__exit__`, return-annotation
  typing, from-import submodule binding, imported module globals,
  template-method dispatch, class-attr types only through `self.`.
- Rust: re-export-only facade files and `mod x;` exist to the graph,
  inline crate paths and grouped/nested `use` join scope, builder chains
  survive one unparseable return type, same-file-wins no longer shadows
  typed type paths, same-named cross-crate types pinned by path/import.
- PHP: namespace-aware `new`, `$x = Class::m()` locals, interface
  member parsing.
- C: a regex-found callable the AST already declared is not a second
  function (jansson do_dump lost all 64 calls to a 1-line twin).
- TypeScript: multi-line generic field types keep their head, declared
  non-class receivers drop, inherited self-calls prefer in-scope ancestors.
- All class languages: class-hierarchy dispatch through typed receivers
  (`reason=dispatch`, capped); `new X(...)` sites bind constructors only;
  bare calls to functions declared in the caller's own body emit nothing;
  candidate lists sorted for determinism.
- change-impact: constructors count as members (`GlobSetBuilder.new`
  reported "declares no method new").
- eval: deterministic declaration claiming when two oracle decls land on
  one symbol; `GROVE_EVAL_MAX_EXAMPLES`; dispatch edges are neither TP
  nor FP under declaration-binding oracles (`ignoredDispatch`).
- `GROVE_TRACE_CALLS=1` prints every call site's candidates, arguments
  and narrowed set, plus the Rust scope walk.
- Requires astkit v0.9.0.

## v0.42.0 - 2026-09-02

- change-impact: `file=` scoping disambiguates same-named types in
  different packages (`Engine.ChangeImpactScoped`); unscoped behavior
  unchanged.
- graph: Java package scope spans Maven/Gradle source roots —
  same-package test callers (src/test/java mirroring src/main/java, no
  import needed) join call resolution and change-impact sets.

## v0.41.0 - 2026-08-30

- graph: Python class attributes join the graph as fields, with
  uses-type/fan-out guards.

## v0.40.0 - 2026-08-30

- change-impact: bare TYPE-NAME queries answer with the type-level
  dependent set instead of dead-ending on the constructor.

## v0.39.0 - 2026-08-29

- framework edges generalize past Java (Angular templates, Flask routes);
  field-anchor change-impact.

## v0.38.0 / v0.38.1 - 2026-08-29

- framework edges: JPA derived queries, template expression language;
  honest completeness reporting (heuristic-refs as a structured field).

## v0.37.0 - 2026-08-28

- index: extractor-version stamp; `--force` actually re-extracts.

## v0.33.0 - v0.36.3 - 2026-08-28

- Mainframe estate: COBOL/JCL parsing conformance corpus, data-flow
  lineage (directional reads/writes, REDEFINES, dataset binding),
  change-impact anchors for mainframe kinds, extensionless-member
  content sniffing, uppercase-extension detection (32% -> 99% include
  resolution).

## v0.30.0 - v0.32.0 - 2026-08-10 - 2026-08-20

- Receiver resolution: multi-hop chains, generic-constraint extends,
  signature-aware interface satisfaction, per-site receiver
  classification for rename plans, Go local types for conversions/call
  results/closure params.

## Earlier removals worth knowing (v0.26-v0.27, 2026-08)

- v0.26.0 REMOVED heuristic test-coverage (`tests`) edges: measured
  4-12% recall against real per-test runtime coverage — an unreliable
  signal shipped as a guarantee is worse than none. Covering-test
  questions answer over resolved `calls` edges (a test that exercises
  code calls it); dead-code reachability verified byte-identical
  before/after.
- v0.27.0 REMOVED embedding-based semantic search (Model2Vec): measured
  2026-08-01 on 15 hand-verified concept queries across 5 corpora, an
  agent guessing one keyword through lexical search beat or tied the
  embedding fallback in 12/15 cases. The graph is calls/types, queried
  lexically.


## v0.29.1 - 2026-08-09

- **Windows:** the v0.29.0 permission tightening is now Unix-only —
  `Chmod(0o700)` on Windows cleared the read-only attribute on a
  deliberately read-only `.grove`, defeating the read-only diagnostics.
  Windows has no POSIX permission bits to tighten.
- eval module: astkit pin caught up with the main module (v0.4.23).

## v0.29.0 - 2026-08-09

Robustness fixes from the 2026-08-09 cross-repo audit.

- **BREAKING — store errors surface instead of returning empty results:**
  `Engine.ICR`, `FileSymbols`, `SnapshotSymbols`, `SnapshotGraph`, and
  `DiffSince` now return an error; every graph-backed method propagates
  rehydration/database failures instead of printing to stderr and answering
  with an empty graph (corruption was indistinguishable from "no matches").
- **Indexer never prunes what it could not see:** a nonexistent/unreadable
  root aborts the run with an error, and files under an unreadable subtree
  are shielded from the deletion pass (a transient FS error could previously
  empty a valid index).
- **Parse failures invalidate stale symbols:** a changed file that fails to
  parse now has its previously stored symbols pruned instead of serving the
  last successfully parsed version.
- **Private index permissions:** `.grove` is created (and tightened) to
  0700 and `grove.db`/WAL/SHM to 0600 — the database stores full source
  bodies.

## v0.6.3 - 2026-06-12

Two precision fixes found by Prism's grafana-scale benchmark
(prism/docs/AB-Test-Payflow-2026-06-12.md):

- **TestsFor traversal confidence gate:** the "tests for X" closure no
  longer follows low-confidence fallback edges (ambiguous cross-file
  bare-name call matches at 0.6, type-use guesses at 0.5), which connected
  unrelated subsystems on monorepos. Direct `tests` edges are unaffected.
  Known limitation: residual cross-subsystem noise can still arrive over
  high-confidence edges when a bare callee name resolves to ≤16 candidates
  (all get 0.95 edges); the durable fix is type-aware callee resolution.
- **GraphDiff rename pairing for common and partially-renamed names:**
  body normalization now blanks only standalone identifier occurrences of
  the symbol's own name (a substring ReplaceAll mangled "Get" inside
  "GetKeys" and broke pairing for short names), and a bounded pairwise
  second pass blanks BOTH names on both sides so mechanical renames that
  leave the old name in the doc comment ("// Get an item…") still pair.
  Both cases previously fell back to removed+addition — breaking flag
  correct, continuity signal lost.

## v0.6.2 - 2026-06-12

Real-repo validation pass (prometheus / django / grafana) plus token
discipline for the MCP surface.

- **Scoped native analyzers:** only languages whose files changed re-run;
  skipped analyzers' stored edges are carried forward. A one-file Go edit
  on a 19k-file polyglot monorepo no longer re-runs the TypeScript
  program check.
- **O(import-depth) import resolution:** package-import matching used a
  per-import scan over every directory (~0.5B string comparisons on
  grafana); slash-suffix lookups produce a bit-identical graph.
- **Diff-based edge persistence:** the edge table is synced by difference
  (batched multi-row writes) instead of delete-everything-reinsert.
- Net effect on grafana (18,979 files / 98.5k symbols / 1.16M edges):
  one-file change 78.3s → 18.7s; cold index 87.4s → 56.6s. README
  publishes the measured table.
- **MCP token discipline:** symbol payloads no longer carry full bodies
  (one grove_query response was ~10.7k tokens; now ~1.1k);
  grove_impact caps at 50 minimal refs with an exact count; all
  responses are compact JSON.

## v0.6.1 - 2026-06-11

- Added `Engine.FileSymbols(ctx, relPath)`: the indexed symbols for one
  file, without paying for a whole-graph snapshot. Supports working-set
  drift checks in Prism.

## v0.6.0 - 2026-06-11

- **GraphDiff rename detection:** a removed symbol whose body matches an
  added one (modulo its own name) is reported as `renamed` instead of an
  unrelated removal + addition. Only unambiguous 1:1 body matches pair;
  trivial bodies never pair. An exported rename is a breaking change
  (callers of the old name break); a pure file move is not.

Accuracy, performance, and trust fixes from the 2026-06-11 assessment
(recorded in the 2026-06-11 repository assessment).

### Fixed — correctness
- **Symbol-ID collisions (critical):** same-named members in one file (two
  receivers' `Close()`, two classes' `__init__`) collapsed into a single
  stored symbol. Qualified names now include the parent
  (`Service.Login`); residual collisions get deterministic ID suffixes.
- **ICR no-match fallback (critical):** an intent matching no symbol
  returned the first 20 symbols alphabetically at confidence 0.9 with real
  lock keys. It now returns an empty region at confidence 0.2 with no locks.
- **Go analyzer environment (critical):** `go list` ran with
  `HOME=<repo>/.grove`, downloading a full per-repo module cache (hundreds
  of MB of read-only files) and breaking GOPRIVATE/.netrc auth. The user
  environment is preserved; legacy `.grove/home` and `.grove/go-build`
  caches are cleaned up on the next index.
- **CertifyDiff hunk mapping:** changed-symbol ranges now cover only the
  lines a hunk actually adds/deletes; context lines no longer mark adjacent
  untouched symbols as changed. Deletion-only hunks map to their enclosing
  symbol.
- **CertifyDiff staleness gate:** changed files whose indexed content no
  longer matches the working tree produce an `index_stale` unknown and
  escalate to `manual_review` instead of silently certifying outdated spans.
- **Test-edge scoping:** `tests` edges are now scoped through the import
  graph (TestOpen no longer "covers" every `Open` in the repo) and gain
  call-site evidence; Rust `#[test]` / JUnit `@Test` / xUnit `[Fact]`
  annotated tests and `tests/`-dir conventions are recognised.
- **Qualified cross-package Go call edges** resolved against the wrong
  package-dir comparison and silently never matched for nested packages.
- Diff paths with traditional `+++ file\t<timestamp>` suffixes parse
  correctly; SQLite LIKE wildcards in file paths are escaped; ICR JSON
  arguments are no longer mis-decoded as base64; engine `Open` surfaces
  rehydration errors; concurrent `Engine.Index` calls are serialized.
- **Python native analyzer** no longer executes repository code at index
  time (`find_spec` imported parent packages' `__init__.py`; resolution is
  now pure-filesystem via `PathFinder`).

### Changed — performance
- No-change reindex short-circuits: persisted edges are reused instead of
  re-running native analyzers and edge construction (~3.7 s → ~35 ms on an
  80-file repo). `grove index --force` re-runs everything.
- Call-edge fallback extracts callees in a single pass instead of matching
  every callable's regex against every body (synthetic 10K-symbol corpus:
  39.7 s → 0.5 s); ambiguous callee names (> 16 cross-file candidates) emit
  no edges instead of fanning out to all of them.
- BFS traversals (Impact, TestsFor, certification) use a per-node inbound
  edge index instead of scanning the whole edge list per visited node.
- Go type-use analysis tokenizes each body once and honours the analyzer
  timeout; per-pair regex compilation removed across analyzers.
- Edge and symbol writes use prepared statements.

### Added
- `PreviewFileSymbols` / `DiffAgainstFileContent` (`pkg/grove`): parse
  in-memory content as if it lived at a path and diff it against a
  snapshot — for callers whose result is not on disk yet, like a git merge
  driver (git writes `%A` to the worktree only after the driver exits).
- **GraphDiff API** (`pkg/grove`: `SnapshotSymbols`, `Diff`, `DiffSince`):
  structural delta between two snapshots matched by stable identity
  (file path + qualified name + kind), with `BreakingChanges` for exported
  symbols removed or re-signatured. Line shifts and content-SHA churn do
  not register — only symbols whose signature or body changed appear. This
  is the primitive for cross-agent drift notification (the Fuse
  stale-context loop).
- Nested `.gitignore`/`.groveignore` files now apply relative to their own
  directory with last-match-wins override, and `**` globs are supported.
- `grove_certify` MCP tool; all MCP tools now publish full JSON schemas
  with per-parameter descriptions.
- Ranked symbol search (exact name > prefix > substring) replacing
  alphabetical-by-path ordering; tighter Impact seed fallback.
- `grove index --force` and `force` argument on `grove_index`.

### Changed — performance (second batch)
- Changed files are parsed on a worker pool (tree-sitter parsing dominates
  cold indexing; astkit engines are concurrency-safe); store writes remain
  serial and ordered, so results are deterministic.
- Embedding vectors are cached by symbol ID across index rebuilds: the
  first query after a delta reindex re-embeds only changed files' symbols
  instead of the whole corpus.

### Removed
- The unused FTS5 mirror (`symbols_fts` + sync triggers): no retrieval
  path ever queried it, while its triggers doubled the cost of every
  symbol write. Existing databases are migrated (table and triggers
  dropped) on next open.
- Vestigial daemon-mode config (`server.port: 7777`) from `grove init`.

## v0.5.0 - 2026-06-07

- Added native semantic analyzers for Go, Python, Java, Rust, C, C++, C#, PHP, JavaScript, and TypeScript.
- Persisted native edge source so graph consumers can distinguish AST, heuristic, and native evidence.
- Fixed symlink-root normalization so `/tmp` and `/private/tmp` resolve consistently during indexing.
- Tightened Go fallback resolution and C++ member extraction to reduce false positives and symbol loss.
- Updated documentation to describe the native enrichment architecture and current release surface.
