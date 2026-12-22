#!/bin/sh
# Starts Kild's Java shim. A Java program cannot change its own environment,
# so the trigger token leaves it here and reaches the shim on standard input:
# neither the function, the process list nor /proc/1/environ shows it.
#
# KILD_JAVA_OPTS replaces the defaults, which suit a small function that starts
# often: the serial collector needs the least memory, and stopping at the first
# compiler (as AWS Lambda does) starts fastest. A function that computes a lot
# runs faster with KILD_JAVA_OPTS=-XX:+UseG1GC. The heap may take 75 % of the
# container's memory instead of Java's 25 %; a later option overrides that.
set -f # the class path's * is Java's
token=$KILD_TRIGGER_TOKEN
unset KILD_TRIGGER_TOKEN
exec java -XX:MaxRAMPercentage=75 ${KILD_JAVA_OPTS:--XX:+UseSerialGC -XX:TieredStopAtLevel=1} \
  -cp '/kild/shim:/kild/classes:/kild/lib/*:/app' kild.Shim <<EOF
$token
EOF
