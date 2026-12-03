# SPDX-License-Identifier: MIT
# Emit the SHA-256 manifest for one native target after validating both targets.
BEGIN { if (arch!="x86_64" && arch!="aarch64") bad=1 }
NF!=4 || ($1!="x86_64" && $1!="aarch64") ||
length($2)!=64 || $2 !~ /^[0-9a-f]+$/ ||
$3 !~ /^[a-z0-9][a-z0-9_+-]*$/ || $4 !~ /^[0-9][0-9a-z._+~]*-r[0-9]+$/ { bad=1; next }
{
    k=$1 SUBSEP $3
    if (k in pins || ($3=="nasm" && $1!="x86_64")) bad=1
    pins[k]=$4
    if ($1==arch) print $2 "  " $3 "-" $4 ".apk"
}
END {
    if (!("x86_64" SUBSEP "nasm" in pins)) bad=1
    for (k in pins) {
        split(k,p,SUBSEP)
        if (p[2]=="nasm") continue
        other=(p[1]=="x86_64" ? "aarch64" : "x86_64") SUBSEP p[2]
        if (!(other in pins) || pins[other]!=pins[k]) bad=1
    }
    for (i=1;i<=2;i++) {
        a=(i==1 ? "x86_64" : "aarch64")
        if (!(a SUBSEP "build-base" in pins) || !(a SUBSEP "linux-headers" in pins) ||
            !(a SUBSEP "gnupg" in pins) || !(a SUBSEP "patch" in pins) || !(a SUBSEP "xz" in pins)) bad=1
    }
    if (bad) exit 1
}
