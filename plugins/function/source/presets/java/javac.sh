# Compiles every .java file of /app in one go: sh javac.sh <javac's options...>
# The names go through a file, quoted as javac reads it, so neither their number nor what is in them matters.
find /app -name '*.java' | sed -e 's/[\\"]/\\&/g' -e 's/.*/"&"/' >/tmp/sources
exec javac "$@" @/tmp/sources
