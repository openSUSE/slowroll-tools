#!/usr/bin/perl -w
# SPDX-License-Identifier: GPL-2.0-only
use strict;
use JSON::XS;
use LWP::Simple qw(get);
use IO::Uncompress::Gunzip qw(gunzip);
use constant DAY => 86400;
use lib "lib";
use common;
use rpm;

$|=1;
our $dryrun = $ENV{DRYRUN}//1;
our $slon = $ENV{slon};
our @delay = (8*DAY, 80*DAY, 150*DAY);
our $changelogurl = 'http://stage3.opensuse.org:18080/cgi-bin/getchangelog?path=';
our @baseurl = ('/source/tumbleweed/repo/oss/', # needs trailing slash
        '/slowroll/repo/src-oss/');
our $changelogdir = "cache/changelog";
our $submitted = 0;
our %exceptions;
our $slobuild=$ENV{slobuild};
our $builddisabled = 0;
END { # also after die
    if($builddisabled) {
        local $?;
        system(qw{osc api -X POST}, "/source/$slobuild?cmd=remove_flag&flag=build");
    }
}
for my $t ("major", "minor", "never", "immediate", "nopatchlevel") {
    $exceptions{$t} = load_list_map "in/$t-update-exceptions";
}
our %coupledupdate; # trigger pkg => [pkgs to update along with it]
for my $group (@{load_list_of_lists("in/coupled-updates")}) {
    my ($trigger, @rest) = @$group;
    push(@{$coupledupdate{$trigger}}, @rest);
}
our %coupledrebuild; # trigger pkg => [pkgs to rebuild on its update]
for my $group (@{load_list_of_lists("in/coupled-rebuilds")}) {
    my ($trigger, @rest) = @$group;
    push(@{$coupledrebuild{$trigger}}, @rest);
}
our %ghcpkgs = %{load_list_map("in/ghcpkgs")}; # all are coupled - see below
our $ghctriggered = 0;
our %submittednow; # avoid double-submits and endless coupling recursion

sub haddelay($$)
{ my ($timestamp, $delay) = @_;
    diag "$delay $timestamp"; # debug
    return ((time - $timestamp) > $delay);
}

my %repo;
for my $repo ("factory", "slos$slon", "slo$slon") {
    $repo{$repo} = load_json("cache/view/$repo.json");
}
$ghcpkgs{$_} = 1 for grep {/^ghc-/ && !/^ghc-bootstrap/} keys %{$repo{factory}};
my $unreproducible = load_list_map("in/build-compare-differed-builds.txt");
my $versionclass = load_json("out/versionclass.json");
my $pkgmapdepcount = load_json("out/pkgmapdepcount");
my @pkgs;
foreach(qw(tumbleweed slowroll)) { push(@pkgs, load_json("cache/$_/primary.pkgs")) }
#my $pkgmapsrcbin = load_json("out/pkgmapsrcbin");
#my %pkgmapbinsrc = ();
#foreach my $src (sort keys %$pkgmapsrcbin) {
#    foreach my $bin (@{$pkgmapsrcbin->{$src}}) {
#        $pkgmapbinsrc{$bin} = $src;
#    }
#}

sub getdepcount($)
{ my $pkg = shift;
    return $pkgmapdepcount->{$pkg}||0;
}


sub getdiff($)
{ my $pkg = shift;
    my @url;
    my @p;
    my @changelog;
    my @changelogf;
    for my $i (0,1) {
        $p[$i] = $pkgs[$i]{$pkg};
        $url[$i] =  $baseurl[$i].$p[$i]{href};
        $changelogf[$i] = "$changelogdir/$i.$pkg-$p[$i]{version}{ver}-$p[$i]{version}{rel}";
    }
    mkdir($changelogdir);
    mkdir($changelogdir."diff");
    my $difffilename = "${changelogdir}diff/$pkg-$p[0]{version}{ver}-$p[0]{version}{rel}-$p[1]{version}{ver}-$p[1]{version}{rel}";
    diag "getdiff @url $difffilename";
    my $diff = cache_or_run($difffilename, sub {
        for my $i (0,1) {
            $changelog[$i] = cache_or_run($changelogf[$i],
                #sub{ `rpm -qp --changelog $url[$i]` # too slow
                sub {
                    $url[$i] =~ s/\+/%2B/g; # URL-encode
                    my $gz = get($changelogurl.$url[$i]);
                    my $c;
                    gunzip(\$gz, \$c);
                    return $c;
            });
        }
        return `diff -uN $changelogf[1] $changelogf[0] | grep --text ^+[^+]`;
    });
    return $diff;
}

sub submit($$);
sub submit($$)
{ my ($pkg, $rev) = @_;
    return if $submittednow{$pkg}++;
    print "submitting $pkg $rev\n";
    if(!$dryrun) {
        if(!$builddisabled) {
            system(qw{osc api -X POST}, "/source/$slobuild?cmd=set_flag&flag=build&status=disable");
            $builddisabled = 1;
        }
        system("tools/submitpackageupdate", $pkg, $rev);
        # TODO store $pkgs[0]->{$pkg}{diff} for consumption by users - e.g. RSS feed
        $submitted++ if $?==0;
    } else { $submitted++ }
    for my $coupled (@{$coupledupdate{$pkg} // []}) {
        next if $exceptions{never}{$coupled};
        diag "coupled update: $pkg triggers $coupled";
        submit($coupled, "latest"); # no-op when it has no pending change
    }
    if($ghcpkgs{$pkg} && !$ghctriggered++) {
        diag "coupled update: $pkg triggers all ghc packages";
        for my $coupled (sort keys %ghcpkgs) {
            next if $exceptions{never}{$coupled};
            submit($coupled, "latest");
        }
    }
    for my $coupled (@{$coupledrebuild{$pkg} // []}) {
        next if $exceptions{never}{$coupled};
        next if $submittednow{$coupled}++;
        print "rebuilding $coupled coupled to $pkg\n";
        if(!$dryrun) {
            system("tools/submitpackagerebuild", $coupled);
            $submitted++ if $?==0;
        } else { $submitted++ }
    }
}

foreach my $pkg (sort keys (%{$versionclass})) {
    my $repopkg = $repo{factory}{$pkg};
    next unless $repopkg;
    next if $submittednow{$pkg}; # coupled to an earlier update
    diag("checking $pkg");
    my $slorepopkg = $repo{"slos$slon"}{$pkg} || $repo{"slo$slon"}{$pkg} ;
    if($slorepopkg && $slorepopkg->{md5} eq $repopkg->{md5}) {
        diag("skip already submitted");
	next;
    }
    my $p = $versionclass->{$pkg};
    my $vercmp = $p->{vercmp};
    next unless $vercmp;
    next if $exceptions{never}{$pkg};
    my $deps = getdepcount $pkg;
    my $diff = getdiff($pkg) unless $vercmp == 255 or $vercmp == 66;
    if($vercmp == 255) {submit($pkg, "latest")}
    next unless $diff;
    # getchangelog prints the disturl on the first line, after a literal quote
    my ($disturl) = $diff =~ m!\A\+"(obs://\S+)!;
    my $rev = disturl2rev($disturl) // die "did not find disturl for $pkg";
    $pkgs[0]->{$pkg}{diff} = $diff;
    my $delay = $delay[0];
    if($vercmp == 255 or $exceptions{immediate}{$pkg}) {
        diag "found new|immediate-update package $pkg - submitting right away";
        $delay = 0;
    } elsif ($vercmp == 65) {
        diag "openSUSE patch update in $pkg $deps";
        # patch-updates should remain compatible
        $delay *= 0.7;
    } elsif ($vercmp == 63 && !$exceptions{nopatchlevel}{$pkg}) {
        diag "upstream patchlevel update a in $pkg $deps";
        # patchlevel-updates should remain compatible
    } elsif ($vercmp >= 3 && !$exceptions{nopatchlevel}{$pkg}) {
        diag "upstream patchlevel update b in $pkg $deps";
        # TODO patchlevel update
    } elsif ($vercmp == 2 && ($exceptions{minor}{$pkg} || $exceptions{major}{$pkg})) {
        diag "upstream minor update exception for $pkg"
    } elsif ($exceptions{major}{$pkg}) {
        diag "upstream major update exception for $pkg"
    } else {
        $delay = $delay[3-$vercmp];
    }
    if($diff =~ /(?:boo|bsc)#\d/) {
        $delay *= 0.7;
    }
    if($diff =~ /reproducible/i) { $delay *= 0.7 }
    if($diff =~ /CVE-20/) {
        if($vercmp >=3 or $delay<10*DAY) {
            $delay = 1;
        } else {
            print "Warning: CVE $diff waiting $delay - manual action might be needed:\ntools/submitpackageupdate $pkg\ntools/submitpackageupdatedelayed $pkg\n";
	}
    }
    if($diff =~ /fix[e ]/i or $diff =~ /bug/i) { $delay *= 0.8125 }
    if($diff =~ /incompatib/i) { $delay *= 1.5 }
    if($unreproducible->{$pkg}) { $delay *= 1.5 }
    # TODO: consider if a package is in SLE or DVD
    # TODO: consider open bugreports
    # TODO: consider if we need a new dep for $pkg - might not be declared in .spec
    if(!haddelay($p->{time}, $delay)) {
        diag "wait some longer with the update of $pkg";
        next
    }
    diag "Diff for $pkg: $diff\n----";
    diag "submit $pkg $rev now after $delay s delay";
    submit($pkg, $rev);
}
print "Submitted: $submitted\n";
print "Total pending: ";
system("ls out/pending/|wc -l")
