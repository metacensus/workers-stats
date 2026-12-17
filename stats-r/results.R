# `results.json`: the library's name, the rows not pooled, and every value the run recorded,
# encoded as the stats library's results.py encodes it.
#
# `values` is `metacensus.v1.AnalysisReceipt.values`: {"ref": "<step>/<name>", "value": "<decimal>"},
# or "<step>/<name>/<paperId>" for one study's. `notPooled` holds each row a not_poolable
# step marked, with its paper and the reason as `AnalysisNotPoolable.Reason` names it.
# `library` is `AnalysisReceipt.library`: metafor, which computes the numbers, at its version.
#
# The same plan and inputs give the same bytes: lists sorted, keys sorted, each value
# printed in plain decimal notation to SIGNIFICANT_DIGITS significant digits, strings
# escaped to ASCII, and nothing about the time, host or paths.

SIGNIFICANT_DIGITS <- 12

library_name <- function() paste0("metafor-", as.character(packageVersion("metafor")))

# value in plain decimal notation, rounded to SIGNIFICANT_DIGITS significant digits; an integer as it is.
decimal <- function(value) {
  if (is.integer(value)) return(as.character(value))
  if (!is.finite(value)) stop(sprintf("cannot record %s", value), call. = FALSE)
  text <- sprintf("%.*e", SIGNIFICANT_DIGITS - 1L, value)
  parts <- regmatches(text, regexec("^(-?)([0-9])\\.([0-9]+)e([-+][0-9]+)$", text))[[1]]
  digits <- sub("0+$", "", paste0(parts[3], parts[4]))
  if (digits == "") return("0")
  point <- as.integer(parts[5]) + 1L
  n <- nchar(digits)
  text <- if (point <= 0) {
    paste0("0.", strrep("0", -point), digits)
  } else if (point >= n) {
    paste0(digits, strrep("0", point - n))
  } else {
    paste0(substr(digits, 1, point), ".", substr(digits, point + 1, n))
  }
  paste0(parts[2], text)
}

encode <- function(values, not_pooled) {
  steps <- vapply(not_pooled, function(r) r$step, "")
  rows <- vapply(not_pooled, function(r) r$rowId, "")
  refs <- sort(names(values), method = "radix")
  document <- list(
    library = library_name(),
    notPooled = not_pooled[order(steps, rows, method = "radix")],
    values = lapply(refs, function(ref) list(ref = ref, value = values[[ref]]))
  )
  charToRaw(paste0(json(document, ""), "\n"))
}

# x as Python's json.dumps(x, sort_keys=True, indent=2, ensure_ascii=True) writes it: x a
# string, a named list or an unnamed list.
json <- function(x, indent) {
  inner <- paste0(indent, "  ")
  if (is.character(x)) return(json_string(x))
  if (length(x) == 0) return(if (is.null(names(x))) "[]" else "{}")
  if (is.null(names(x))) {
    items <- vapply(x, function(v) paste0(inner, json(v, inner)), "")
    return(paste0("[\n", paste(items, collapse = ",\n"), "\n", indent, "]"))
  }
  keys <- sort(names(x), method = "radix")
  items <- vapply(keys, function(k) paste0(inner, json_string(k), ": ", json(x[[k]], inner)), "")
  paste0("{\n", paste(items, collapse = ",\n"), "\n", indent, "}")
}

json_string <- function(s) {
  cp <- utf8ToInt(enc2utf8(s))
  # Above U+FFFF, a surrogate pair.
  wide <- cp > 0xffff
  if (any(wide)) {
    v <- cp - 0x10000
    pairs <- rbind(0xd800 + v %/% 0x400, 0xdc00 + v %% 0x400)
    cp <- unlist(lapply(seq_along(cp), function(i) if (wide[i]) pairs[, i] else cp[i]))
  }
  out <- sprintf("\\u%04x", cp)
  plain <- cp >= 0x20 & cp <= 0x7e
  out[plain] <- intToUtf8(cp[plain], multiple = TRUE)
  short <- c(`34` = "\\\"", `92` = "\\\\", `10` = "\\n", `13` = "\\r", `9` = "\\t", `8` = "\\b", `12` = "\\f")
  named <- as.character(cp) %in% names(short)
  out[named] <- short[as.character(cp[named])]
  paste0("\"", paste(out, collapse = ""), "\"")
}
