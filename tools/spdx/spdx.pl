#!/usr/bin/perl
# SPDX-License-Identifier: Apache-2.0
#
# spdx.pl apply|check|list [ROOT]
# SPDX licence headers for the source files of each component (licence per directory as in CONTRIBUTING.md).
#
#   apply  add the one-line header to every covered source file that has none (idempotent, re-runnable)
#   check  exit 1 if a covered source file has no header or a different licence; prints "path: reason"
#   list   print "LICENCE path" for every covered file (what apply/check look at)
#
# Files come from `git ls-files` when ROOT is a git work tree, else from a walk of ROOT (an exported tree before
# its commit). Everything that cannot carry a comment or is not ours (JSON, Markdown, images, models, lockfiles,
# test data, signed seeds, brand assets, export templates) is not covered here; REUSE.toml annotates it instead.
# Header form: one comment line, "<comment> SPDX-License-Identifier: <id>", placed after a shebang, an XML
# declaration, Dockerfile parser directives or the Astro frontmatter fence, and followed by a blank line where
# the language needs it (Go: keeps the package doc comment and //go:build lines separate).
use strict;
use warnings;
use File::Find;

my $TAG = 'SPDX-' . 'License-Identifier:';    # built from parts so scanners do not read this file's code as a tag

# Component directory => licence (LIC1: Apache-2.0 for all public code). The first matching prefix wins.
# Prose docs are not covered here; REUSE.toml annotates them CC-BY-4.0.
my @COMPONENTS = (
    [ 'server/'      => 'Apache-2.0' ],
    [ 'node-linux/'  => 'Apache-2.0' ],
    [ 'mqtt-bridge/' => 'Apache-2.0' ],
    [ 'app/'         => 'Apache-2.0' ],
    [ 'deploy/'      => 'Apache-2.0' ],
    [ 'client/'      => 'Apache-2.0' ],
    [ 'bc-ed25519/'  => 'Apache-2.0' ],
    [ 'sdk/'         => 'Apache-2.0' ],
    [ 'tools/'       => 'Apache-2.0' ],
    [ 'website/'     => 'Apache-2.0' ],
);

# Files whose licence differs from their directory (none at present; kept for future third-party files).
my @OVERRIDES = (
);

# Not covered: data, fixtures, third-party or unlicensed content, files whose bytes are signed.
my @SKIP = (
    qr{(?:^|/)testdata/},
    qr{(?:^|/)src/test/resources/},
    qr{^node-linux/test/(?:sample-|models\.sha256)},
    qr{^server/seed/},                     # signed seed recipes and registry (re-sign after any edit)
    qr{^tools/brand/},                     # brand assets: not licensed, all rights reserved
    qr{^tools/oss-export/templates/},      # files the export installs; they take the licence of where they land
    qr{^website/src/content/},             # docs content, CC-BY-4.0 via REUSE.toml
    qr{(?:^|/)pnpm-lock\.yaml$},
    qr{(?:^|/)(?:node_modules|build|dist-ssr|\.astro|\.gradle)/},
);

# Comment style by file name.
sub style {
    my ($p) = @_;
    my $b = $p =~ s{.*/}{}r;
    return 'hash' if $b eq 'Dockerfile' || $b eq 'Makefile';
    my ($ext) = $b =~ /\.([^.]+)$/ or return;
    return 'slash' if $ext =~ /^(?:go|java|kt|kts|aidl|js|mjs|cjs|jsx|ts|tsx)$/;
    return 'hash'  if $ext =~ /^(?:py|sh|bash|pl|pm|ya?ml|toml|service|timer|conf|pro)$/;
    return 'css'   if $ext eq 'css';
    return 'astro' if $ext eq 'astro';
    return 'gotmpl' if $ext eq 'html' && $p =~ m{^server/};    # html/template: a template comment emits nothing
    return 'xml'   if $ext =~ /^(?:xml|html)$/;
    return;
}

sub licence_for {
    my ($p) = @_;
    for (@SKIP) { return if $p =~ $_ }
    for (@OVERRIDES) { return $_->[1] if $p =~ $_->[0] }
    for (@COMPONENTS) { return $_->[1] if index($p, $_->[0]) == 0 }
    return;
}

sub files {
    my ($root) = @_;
    my @f;
    if (-e "$root/.git" && system("git -C '$root' rev-parse --is-inside-work-tree >/dev/null 2>&1") == 0) {
        local $/ = "\0";
        open my $g, '-|', 'git', '-C', $root, 'ls-files', '-z' or die "git ls-files: $!";
        while (<$g>) { chomp; push @f, $_ if -f "$root/$_" && !-l "$root/$_" }
        close $g or die "git ls-files failed\n";
    } else {
        find({ no_chdir => 1, wanted => sub {
            if (-d $_ && m{/(?:\.git|node_modules)$}) { $File::Find::prune = 1; return }
            push @f, substr($_, length($root) + 1) if -f $_ && !-l $_;
        } }, $root);
    }
    return sort @f;
}

sub generated { $_[0] =~ /\A(?:[^\n]*\n){0,10}?[^\n]*(?:Code generated .* DO NOT EDIT|\@generated)/ }

# existing identifier in the first lines, or undef
sub current {
    my ($text) = @_;
    my $n = 0;
    for my $l (split /\n/, $text, 16) {
        last if ++$n > 15;
        return $1 if $l =~ /\Q$TAG\E\s*(\S+(?:\s+(?:OR|AND|WITH)\s+\S+)*)/;
    }
    return;
}

sub with_header {
    my ($text, $style, $id) = @_;
    my $h = "$TAG $id";
    my ($pre, $rest) = ('', $text);
    my $take = sub { my ($re) = @_; if ($rest =~ s/\A($re)//) { $pre .= $1; return 1 } return 0 };
    if ($style eq 'slash') {
        $take->(qr/#![^\n]*\n/);
        my $sep = $rest =~ /\A\n/ ? '' : "\n";
        return "$pre// $h\n$sep$rest";
    }
    if ($style eq 'hash') {
        $take->(qr/#![^\n]*\n/);
        $take->(qr/#[^\n]*coding[:=][^\n]*\n/);                       # Python encoding line stays second
        1 while $take->(qr/#\s*(?:syntax|escape|check)\s*=[^\n]*\n/i);  # Dockerfile parser directives come first
        return "$pre# $h\n$rest";
    }
    return "/* $h */\n$rest" if $style eq 'css';
    if ($style eq 'astro') {
        return "---\n// $h\n$rest" if $rest =~ s/\A---[ \t]*\n//;
        return "---\n// $h\n---\n$rest";
    }
    return "{{/* $h */ -}}\n$rest" if $style eq 'gotmpl';
    if ($style eq 'xml') {
        $take->(qr/<\?xml[^>]*\?>[ \t]*\n/);
        return "$pre<!-- $h -->\n$rest";
    }
    die "no style $style";
}

my ($mode, $root) = @ARGV;
$mode //= '';
die "usage: spdx.pl apply|check|list [ROOT]\n" unless $mode =~ /^(?:apply|check|list)$/;
$root //= '.';
$root =~ s{/+$}{} unless $root eq '/';

my ($covered, $added, $bad) = (0, 0, 0);
for my $p (files($root)) {
    my $id = licence_for($p) or next;
    my $style = style($p) or next;
    my $path = "$root/$p";
    open my $in, '<:raw', $path or die "$p: $!";
    my $text = do { local $/; <$in> };
    close $in;
    next if $text =~ /\0/;          # binary
    next if generated($text);
    $covered++;
    if ($mode eq 'list') { print "$id $p\n"; next }
    my $have = current($text);
    if (defined $have) {
        next if $have eq $id;
        print "$p: licence $have, expected $id\n";
        $bad++;
        next;
    }
    if ($mode eq 'check') { print "$p: no $TAG $id header\n"; $bad++; next }
    open my $out, '>:raw', $path or die "$p: $!";
    print $out with_header($text, $style, $id);
    close $out or die "$p: $!";
    $added++;
}
if ($mode eq 'apply') {
    print "spdx: $covered covered files, $added headers added, $bad with a different licence (left as is)\n";
} elsif ($mode eq 'check') {
    print "spdx: $covered covered files, $bad problems\n";
}
exit($bad ? 1 : 0);
