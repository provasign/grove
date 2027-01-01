# Grove Threat Model

Grove reads repositories it does not control, runs compilers and build tools
on them where it is allowed to, and keeps symbols, pieces of source, paths and
links in SQLite.

Assets are the confidentiality of repositories, the integrity of the graph,
the credentials and files of the person who runs Grove, the availability of
the host, and the integrity of releases. Boundaries are the repository's files
and symbolic links, the processes Grove starts, the SQLite store, the
consumers of the Go, CLI and MCP APIs, and the release pipeline.

## Trusted and untrusted repositories

**By default a repository is trusted, and indexing it can run its code.** The
compiler passes ask its own build for the class path (Maven, Gradle), load its
own TypeScript, run `go list`, which can start a C compiler, and start
rust-analyzer, which runs build scripts and macros. That is what makes their
answers exact, and it is what opening the repository in an IDE or building it
does. Do not index a repository this way that you would not build.

**Untrusted mode** (`GROVE_UNTRUSTED=1`, `Config.Untrusted`) is for the
others. It is meant to run nothing that the repository brings or names, and to
fetch nothing for it:

- No build tool and no compiler plugin of its own is started. TypeScript comes
  from outside the repository or its pass is left out.
- Go packages are listed without cgo, without a module proxy, without another
  toolchain and without version control data.
- Every git that Grove starts, or that a tool below it starts, ignores
  the file system monitor the repository configures.
- An index, a class path or a listing that the repository has committed is
  removed and not used.

In both modes:

- Child processes get a short list of environment variables. Credentials are
  passed to a build only when the user names them (`GROVE_BUILD_ENV`).
- Helpers that look for code where they run are started in a folder of the
  user's own.
- Nothing is read or written through a symbolic link in `.grove`, or through
  `.grove` as one. Such a repository is not opened.
- Files with the names of credential stores are not read, and neither is what
  `.gitignore` leaves out. A link counts as the file it leads to, and one that
  leads out of the repository is left out. This holds for the index and for
  the scans a query makes.
- Named pipes and devices are not opened. Files have a size limit and a time
  limit; code nested too deep for a grammar is refused; a panic in one
  analyzer or on one file is that one's failure.
- User names, tokens and passwords in the URLs of build files and lockfiles
  are taken out before anything is listed.

Evidence carries its source and confidence, certification answers "review by
hand" where it cannot map a change, and `grove doctor` shows the state of the
index and of the analyzers.

## What remains

- An unpacked archive can hold a `.grove` folder with an index made by
  somebody else. Outside git nothing tells it from one made here. Delete
  `.grove` from an archive before you index it.
- A file made for the purpose can still cost much time or memory, in Grove or
  in a compiler. Set limits on the process when indexing strangers' code on a
  shared host.
- In trusted mode a build tool reads the configuration of the repository and
  of the user, and does what it says.
- Reflection, generated code and dynamic calls are not fully seen.
- The store contains pieces of private source. It is readable by the user
  who made it. Protect and delete it with the repository, and do not publish
  it or attach it to an issue.
