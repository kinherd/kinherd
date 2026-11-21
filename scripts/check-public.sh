#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# check-public.sh: public-hygiene check for a source tree and its git metadata.
#
# Fails on references to code-generation tools and their attribution trailers, tool config files
# (by name), and the staging marker of a non-publishable export. Prints "path:line:rule" per hit
# and nothing else about a match. Exit 0 clean, 1 hits, 2 usage error. Needs bash and core perl.
#
# Usage:
#   check-public.sh [opts] tree DIR         every file in DIR (tracked files only when DIR is the top
#                                           of a git work tree, unless --all-files): text and names
#   check-public.sh [opts] git REPO         commit messages, author and committer names and e-mails,
#                                           branch and tag names of REPO
#   check-public.sh [opts] names NAME...    branch or tag names given on the command line
#   check-public.sh [opts] msg FILE...      commit message files
# Options:
#   --range REV-RANGE   git: only these commits (e.g. BASE..HEAD); default: all refs
#   --no-refs           git: do not check the repository's branch and tag names
#   --all-files         tree: walk the file system even in a git work tree (.git is always skipped)
#   --staging-ok        do not fail on the staging marker (only for checking a staging export)
#   --exclude PREFIX    tree: skip paths starting with PREFIX (repeatable)
#
# Allowlist logic (see the rule table below):
#   - The API vendor name is allowed on a line that is about the API (an API, Messages, x-api-key,
#     version header, apiconv or route context) and in the API compatibility code and docs
#     (server/internal/apiconv/, docs/api/<vendor>*). Its noreply address is never allowed.
#   - "agent" alone, user agent, ssh-agent and SSH agent are not matched; only the compound terms are.
#   - The editor name is matched as a tool only (its dot-folder or rules file, "<name> IDE/editor"),
#     so a database or pagination cursor is not a hit.
#   - "generated with/by" is a hit only when a tool name follows it, or at the start of a line
#     (the trailer form). "a key generated with an EC curve" is fine.
#   - This script excludes itself by path, and its patterns are assembled from fragments so its own
#     text does not match them.
set -euo pipefail
command -v perl >/dev/null || { echo "check-public: perl is required" >&2; exit 2; }
SELF=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)/$(basename "${BASH_SOURCE[0]}")
exec perl -x "${BASH_SOURCE[0]}" "$SELF" "$@"

#!perl
use strict;
use warnings;
use Cwd qw(abs_path);

my $self = shift @ARGV;
my %o = (range => undef, refs => 1, all => 0, staging_ok => 0, exclude => []);
while (@ARGV && $ARGV[0] =~ /^--/) {
    my $a = shift @ARGV;
    if    ($a eq '--range')      { $o{range} = shift @ARGV // usage(); }
    elsif ($a eq '--no-refs')    { $o{refs} = 0; }
    elsif ($a eq '--all-files')  { $o{all} = 1; }
    elsif ($a eq '--staging-ok') { $o{staging_ok} = 1; }
    elsif ($a eq '--exclude')    { push @{ $o{exclude} }, shift(@ARGV) // usage(); }
    elsif ($a eq '--help')       { usage(0); }
    else                         { usage(); }
}
my $mode = shift @ARGV // usage();
sub usage { my $rc = shift // 2; print STDERR "usage: check-public.sh [opts] tree DIR | git REPO | names NAME... | msg FILE...\n"; exit $rc; }

# ---- patterns: assembled from fragments so this file does not match itself ----
my $C  = 'cla' . 'ude';
my $A  = 'anth' . 'ropic';
my ($SOR, $OS, $PILOT, $GPT, $DEX) = ('s' . 'or', 'o' . 's', 'pi' . 'lot', 'g' . 'pt', 'd' . 'ex');
my $WTA = 'work' . 'tree-agent';
my $NB = '(?<![A-Za-z0-9])';          # boundary: underscore and punctuation count as separators
my $NA = '(?![A-Za-z0-9])';
my $tools = join '|', $C, 'chat' . 'gpt', 'co' . 'pilot', 'co' . 'dex', 'cur' . 'sor', 'gem' . 'ini', 'gpt-?\d', 'llm', 'an? ai', 'ai';
my @text_rules = (
    [ "$C-code",          qr/${NB}$C[\s_-]*code$NA/i ],
    [ $C,                 qr/${NB}$C$NA/i ],
    [ "$A-email",         qr/noreply\@$A\.com/i ],
    [ $A,                 qr/${NB}$A$NA/i, 'vendor' ],
    [ 'co-authored-by',   qr/${NB}co-author(?:ed)?-by$NA/i ],
    [ 'generated-with',   qr/(?:^[^\w\n]*generated with$NA|${NB}generated (?:with|by) [\[(]?(?:$tools)$NA)/im ],
    [ 'ai-assistant',     qr/${NB}(?:ai|coding|code|llm)[\s-]+assistants?$NA/i ],
    [ 'ai-agent',         qr/${NB}(?:ai|coding|code|llm|lead|sub)[\s-]?agents?$NA/i ],
    [ 'agent-worktree',   qr/${NB}(?:$WTA|agent-[0-9a-f]{8,})$NA/i ],
    [ "tui$OS",           qr/${NB}tui$OS$NA/i ],
    [ 'copilot',          qr/${NB}co$PILOT$NA/i ],
    [ 'chatgpt',          qr/${NB}chat-?$GPT$NA/i ],
    [ 'codex',            qr/${NB}co$DEX$NA/i ],
    [ 'cursor-tool',      qr/(?:(?:^|[\s"'`(\/=\[])\.cur$SOR(?:rules|ignore)?(?:\/|$NA)|${NB}cur$SOR[\s-]+(?:ide|editor|ai|composer|agent)$NA|${NB}cur$SOR\.(?:sh|com|so)$NA)/im ],
    [ 'written-by-ai',    qr/${NB}(?:written|authored|produced) (?:by|with) (?:an? )?(?:ai|llm|$C)$NA/i ],
);
# context in which the API vendor name is fine
my $vendor_ctx = qr/${NB}(?:apis?|messages?|x-api-key|$A-(?:version|beta)|apiconv|compatib\w*|sdks?)$NA|\/$A$NA|(?:^|\s)(?:import|from)\s+$A$NA|\@$A-ai\/|${NB}$A\.$A$NA/i;
my $vendor_path = qr{(?:^|/)(?:server/internal/apiconv/|docs/api/$A[^/]*$)}i;
# file and directory names
my @name_rules = (
    [ 'tool-file', qr{(?:^|/)(?:\.?$C(?:\.md|\.json)?|AGENTS\.md|GEMINI\.md|\.cur$SOR(?:rules|ignore)?|\.windsurfrules|\.aider[^/]*|\.continue|\.co$DEX|\.tui$OS|co$PILOT-instructions\.md|\.github/(?:co$PILOT[^/]*|instructions|prompts|chatmodes))(?:/|$)}i ],
    [ 'staging-marker', qr{(?:^|/)STAGING-NOT-PUBLISHABLE$}, 'staging' ],
);
my $staging_msg = qr/NOT PUBLISHABLE/;

my %hits;
sub hit { my ($where, $line, $rule) = @_; $hits{"$where:$line:$rule"} = 1; }

# scan one string (multi-line); $where = label printed, $path = path for the vendor allowlist
sub scan_text {
    my ($where, $text, $path) = @_;
    my $vendor_ok_file = defined $path && $path =~ $vendor_path;
    my $ln = 0;
    my %seen;
    for my $line (split /\n/, $text, -1) {
        $ln++;
        next unless $line =~ /[a-z]/i;
        for my $r (@text_rules) {
            my ($name, $re, $kind) = @$r;
            next unless $line =~ $re;
            if (($kind // '') eq 'vendor') {
                next if $vendor_ok_file || $line =~ $vendor_ctx || $line =~ $text_rules[2][1];
            }
            next if $name eq $C && $line =~ $text_rules[0][1];    # already reported as the compound
            hit($where, $ln, $name) unless $seen{"$ln\t$name"}++;
        }
    }
}

sub scan_name {
    my ($where, $name) = @_;
    for my $r (@name_rules) {
        my ($rn, $re, $kind) = @$r;
        next if ($kind // '') eq 'staging' && $o{staging_ok};
        if ($name =~ $re) { hit($where, 0, $rn); return; }
    }
    # the text rules apply to names too (a file called after a tool, a branch named after one)
    for my $r (@text_rules) {
        my ($rn, $re, $kind) = @$r;
        my $n = $name =~ s{[/_.]}{ }gr;
        next unless $n =~ $re || $name =~ $re;
        next if ($kind // '') eq 'vendor' && ($name =~ $vendor_path || $name =~ $vendor_ctx);
        next if $rn eq $C && ($n =~ $text_rules[0][1]);
        hit($where, 0, $rn);
    }
}

sub git_out {
    my @cmd = @_;
    open my $fh, '-|', @cmd or die "check-public: cannot run git\n";
    local $/; my $out = <$fh> // ''; close $fh;
    die "check-public: git failed: @cmd[3..$#cmd]\n" if $?;
    return $out;
}

if ($mode eq 'tree') {
    my $dir = shift @ARGV // usage();
    usage() if @ARGV || !-d $dir;
    my $root = abs_path($dir);
    my @files;
    my $top = '';
    if (!$o{all} && -e "$root/.git") {
        $top = abs_path(git_out('git', '-C', $root, 'rev-parse', '--show-toplevel') =~ s/\s+$//r);
    }
    if (!$o{all} && $top eq $root) {
        @files = grep { length } split /\0/, git_out('git', '-C', $root, 'ls-files', '-z');
    } else {
        my @stack = ('');
        while (@stack) {
            my $d = pop @stack;
            opendir my $dh, (length $d ? "$root/$d" : $root) or next;
            for my $e (sort readdir $dh) {
                next if $e eq '.' || $e eq '..' || ($d eq '' && $e eq '.git');
                my $rel = length $d ? "$d/$e" : $e;
                if (-d "$root/$rel" && !-l "$root/$rel") { push @stack, $rel; scan_name($rel, $rel); next; }
                push @files, $rel;
            }
            closedir $dh;
        }
    }
    FILE: for my $rel (sort @files) {
        for my $x (@{ $o{exclude} }) { next FILE if index($rel, $x) == 0; }
        my $p = "$root/$rel";
        next if -e $p && !-l $p && (abs_path($p) // '') eq $self;
        scan_name($rel, $rel);
        next if -l $p || !-f $p;
        open my $fh, '<:raw', $p or next;
        my $text = do { local $/; <$fh> } // '';
        close $fh;
        next if index(substr($text, 0, 8192), "\0") >= 0;    # binary
        scan_text($rel, $text, $rel);
    }
} elsif ($mode eq 'git') {
    my $repo = shift @ARGV // usage();
    usage() if @ARGV;
    my @range = defined $o{range} ? ($o{range}) : ('--all');
    my $log = git_out('git', '-C', $repo, 'log', '--no-color', '--format=%H%x00%an%x00%ae%x00%cn%x00%ce%x00%B%x00%x1e', @range, '--');
    for my $rec (split /\x1e\n?/, $log) {
        next unless $rec =~ /\S/;
        my ($sha, $an, $ae, $cn, $ce, $body) = split /\0/, $rec, 7;
        my $id = 'commit/' . substr($sha, 0, 12);
        scan_text("$id:author", "$an <$ae>", undef);
        scan_text("$id:committer", "$cn <$ce>", undef);
        scan_text("$id:message", $body // '', undef);
        hit("$id:message", 1, 'staging-commit') if !$o{staging_ok} && ($body // '') =~ $staging_msg;
    }
    if ($o{refs}) {
        for my $ref (split /\n/, git_out('git', '-C', $repo, 'for-each-ref', '--format=%(refname)', 'refs/heads', 'refs/tags', 'refs/remotes')) {
            next if $ref =~ m{^refs/remotes/[^/]+/HEAD$};
            scan_name("ref/$ref", $ref =~ s{^refs/(?:heads|tags|remotes/[^/]+)/}{}r);
        }
    }
} elsif ($mode eq 'names') {
    usage() unless @ARGV;
    scan_name("name/$_", $_) for grep { length } @ARGV;
} elsif ($mode eq 'msg') {
    usage() unless @ARGV;
    for my $f (@ARGV) {
        open my $fh, '<', $f or die "check-public: cannot read $f\n";
        my $t = do { local $/; <$fh> } // '';
        close $fh;
        scan_text($f, $t, undef);
        hit($f, 1, 'staging-commit') if !$o{staging_ok} && $t =~ $staging_msg;
    }
} else {
    usage();
}
print "$_\n" for sort keys %hits;
exit(%hits ? 1 : 0);
