# R's q writes a string as Python's repr does, so the two runners' messages agree and the worker's log masks
# each value whole. The wants are repr's output on the same values.
#
# Rscript --vanilla quote.R, in the image.

here <- "/opt/stats-r"
source(file.path(here, "plan.R"))

# value, then repr's output for it.
cases <- list(
  c("plain", "'plain'"),
  c("", "''"),
  c("C:\\", "'C:\\\\'"),
  c("bob's", "\"bob's\""),
  c("say \"hi\"", "'say \"hi\"'"),
  c("bob's \"x\"", "'bob\\'s \"x\"'"),
  c("a\\'b", "\"a\\\\'b\""),
  c("a\nb\r\tc", "'a\\nb\\r\\tc'"),
  c("\001\177", "'\\x01\\x7f'"),
  c("\u00e9", "'\u00e9'"),
  c("\U0001f600", "'\U0001f600'"),
  c("\u200b", "'\\u200b'"),
  c("\u2028", "'\\u2028'"),
  c("\u0085\u00a0", "'\\x85\\xa0'"),
  c("\ue000", "'\\ue000'"),
  c("\U0010ffff", "'\\U0010ffff'")
)
failures <- character()
for (k in cases) {
  got <- q(k[1])
  if (!identical(got, k[2])) failures <- c(failures, sprintf("q(%s) is %s; want %s", encodeString(k[1]), got, k[2]))
}
if (length(failures)) stop(paste(c("", failures), collapse = "\n"))
cat("quote ok\n")
