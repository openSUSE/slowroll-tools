# obsapi: talking to OBS quickly

`osc api` spends about 0.2 s of CPU starting python for every call, which adds up
over the thousands of calls a run makes. `tools/obsapi` is a small Go client for
the same REST API. Build it once with `make tools/obsapi`.
`tools/findcireleasecounter` falls back to `osc api` when it is missing or fails.

    tools/obsapi /build/$slou/_result                 # like osc api
    tools/obsapi -X POST "/source/$slobuild?cmd=set_flag&flag=build&status=disable"
    tools/obsapi -X PUT -T meta.xml /source/$prj/_meta

The real gain is batch mode, which reads one request per line -
`[METHOD] PATH [OUTFILE]` - and sends them over kept-alive connections, `-P` at a
time (default 4):

    sed 's,.*,/build/openSUSE:Factory/standard/x86_64/&/_buildinfo &,' pkglist |
        tools/obsapi batch -P 3

Responses without an `OUTFILE` go to stdout in input order. An `OUTFILE` only
appears once its response has arrived completely, and never for a failed request.
Failures are reported on stderr and the rest of the batch still runs. The exit
status is 1 if any request failed and 9 if `$sloguard` refused one.

It authenticates from `~/.netrc` like `tools/osc.sh`, honours `$apiurl`, and
applies the `$sloguard` rule of `osc_guard`, a little more strictly, to every
request that is not a GET or HEAD. It keeps the session cookie in
`~/.local/state/osc/cookiejar-obsapi`. It knows nothing about working copies or
the higher-level `osc` commands.
