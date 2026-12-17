# R's stats-run against the stats library's: the fixture plan records the same refs and rows
# not pooled as the library's results.json, each value within a relative 1e-9 of it (an
# absolute 1e-12 near zero), and reruns to the same bytes.
#
# Rscript --vanilla parity.R <stats/fixtures>, in the image.

fixtures <- commandArgs(TRUE)[1]
bcg <- file.path(fixtures, "bcg")

run <- function(out) {
  status <- system2("stats-run", c(file.path(bcg, "plan.json"), file.path(bcg, "inputs"), out))
  stopifnot(status == 0)
  out
}
a <- run(tempfile())
b <- run(tempfile())

got <- jsonlite::read_json(file.path(a, "results.json"))
want <- jsonlite::read_json(file.path(bcg, "results.json"))
stopifnot(identical(got$library, paste0("metafor-", packageVersion("metafor"))))
stopifnot(identical(got$notPooled, want$notPooled))
refs <- function(d) vapply(d$values, function(v) v$ref, "")
stopifnot(identical(refs(got), refs(want)))

value <- function(d) as.numeric(vapply(d$values, function(v) v$value, ""))
g <- value(got)
w <- value(want)
off <- abs(g - w) > pmax(1e-9 * abs(w), 1e-12)
if (any(off)) stop("off the library's: ", paste(refs(want)[off], collapse = ", "))
cat(sprintf("max relative deviation %g\n", max(ifelse(w == 0, abs(g), abs(g - w) / abs(w)))))

for (name in list.files(a)) {
  if (!identical(readBin(file.path(a, name), "raw", 1e7), readBin(file.path(b, name), "raw", 1e7))) stop(name, " differs on a rerun")
}
stopifnot(identical(sort(list.files(a)), c("bcg-or.svg", "bcg-rr.svg", "results.json")))
