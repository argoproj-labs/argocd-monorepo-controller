// Git browse and commit URLs, for links that behave exactly like Argo CD's own.
//
// This is a port of Argo CD's UI helpers, with the TypeScript annotations removed
// and nothing else changed. Keeping it a faithful copy is the point: the host
// quirks it encodes - Bitbucket Server's browse URLs differing from its clone
// URLs, GitLab's /-/ prefix, Bitbucket's commits vs commit - are easy to get
// subtly wrong, and any divergence would make our links disagree with the ones
// in the built in status panel items.
//
// Sources, all Apache-2.0, the same licence as this repository:
//   repoUrl, revisionUrl and their helpers
//       ui/src/app/shared/components/urls.ts
//   isSHA
//       ui/src/app/shared/components/revision.tsx
//   isValidURL
//       ui/src/app/shared/utils.ts
//
// Based on Argo CD's repository and revision URL helpers, with additional
// support for Azure DevOps. Unsupported hosts, including self-hosted GitLab
// and Gitea, return null.

import gitUrlParse from 'git-url-parse';

// Accepts abbreviated and sha256: prefixed revisions, and decides whether a URL
// points at a commit or at a tree. This is NOT interchangeable with the stricter
// full SHA test the extension uses to decide whether a revision may be
// abbreviated for display - that one must only match a complete 40 character SHA.
export const isSHA = (revision) => {
    if (revision.startsWith('sha256:')) {
        const hashOnly = revision.replace('sha256:', '');
        return hashOnly.match(/^[a-f0-9]{8,69}$/) !== null;
    }
    // https://stackoverflow.com/questions/468370/a-regex-to-match-a-sha1
    return revision.match(/^[a-f0-9]{5,40}$/) !== null;
};

export function isValidURL(url) {
    try {
        const parsedUrl = new URL(url);
        return parsedUrl.protocol !== 'javascript:' && parsedUrl.protocol !== 'data:' && parsedUrl.protocol !== 'vbscript:';
    } catch {
        try {
            // Try parsing as a relative URL.
            const parsedUrl = new URL(url, window.location.origin);
            return parsedUrl.protocol !== 'javascript:' && parsedUrl.protocol !== 'data:' && parsedUrl.protocol !== 'vbscript:';
        } catch {
            return false;
        }
    }
}

// Returns true for self-hosted Bitbucket Server instances.
// git-url-parse sets source='bitbucket-server' for HTTPS clone URLs (which contain /scm/
// in their path) and for SCP-style SSH clone URLs that also include /scm/. For SSH clone
// URLs without the /scm/ prefix (e.g. ssh://git@HOST:7999/PROJECT/repo.git) it does not
// set that source, so we additionally check the resource hostname.
function isBitbucketServer(parsed) {
    return parsed.source === 'bitbucket-server' || (parsed.resource.startsWith('bitbucket') && parsed.source !== 'bitbucket.org');
}

function supportedSource(parsed) {
    return parsed.resource.startsWith('github') || parsed.source === 'bitbucket.org' || isBitbucketServer(parsed) || parsed.source === 'gitlab.com';
}

// Bitbucket Server browse URLs differ from clone URLs:
//   clone:  https://HOST/scm/~user/repo.git  or  https://HOST/scm/PROJECTKEY/repo.git
//   browse: https://HOST/users/user/repos/repo  or  https://HOST/projects/PROJECTKEY/repos/repo
function bitbucketServerBrowseUrl(parsed) {
    const port = parsed.port ? `:${parsed.port}` : '';
    const host = `${protocol(parsed.protocol)}://${parsed.resource}${port}`;
    const owner = parsed.owner;
    // Personal repos use the ~ prefix in the clone URL owner
    if (owner.startsWith('~')) {
        return `${host}/users/${owner.slice(1)}/repos/${parsed.name}`;
    }
    return `${host}/projects/${owner}/repos/${parsed.name}`;
}

function protocol(proto) {
    return proto === 'ssh' ? 'https' : proto;
}

// Follow Argo CD's Azure DevOps URL handling: use git-url-parse for
// standard URLs and parse legacy Visual Studio project paths separately.
function azureDevOpsRepoUrl(url) {
    // git-url-parse misinterprets uppercase Azure DevOps SSH hostnames.
    const normalized = url
        .replace(/^git@ssh\.dev\.azure\.com:/i, 'git@ssh.dev.azure.com:')
        .replace(/^git@vs-ssh\.visualstudio\.com:/i, 'git@vs-ssh.visualstudio.com:')
        .replace(/^ssh:\/\/git@ssh\.dev\.azure\.com\//i, 'ssh://git@ssh.dev.azure.com/')
        .replace(/^ssh:\/\/git@vs-ssh\.visualstudio\.com\//i, 'ssh://git@vs-ssh.visualstudio.com/');

    // Reject encoded path separators before git-url-parse decodes them.
    // Otherwise repo%2Fother could silently become a different repository.
    if (/^https?:\/\//i.test(normalized)) {
        let input;
        try {
            input = new URL(normalized);
        } catch {
            return null;
        }
        if (/%(?:2f|5c)/i.test(input.pathname)) {
            return null;
        }
    }

    let parsed;
    try {
        parsed = gitUrlParse(normalized);
    } catch {
        return null;
    }

    const resource = parsed.resource.toLowerCase();
    const isSSH = resource === 'ssh.dev.azure.com' ||
        resource === 'vs-ssh.visualstudio.com';
    const isLegacy = /^[^.]+\.visualstudio\.com$/.test(resource);

    if (resource !== 'dev.azure.com' && !isSSH && !isLegacy) {
        return null;
    }

    let organization;
    let project = '';
    let repository;

    if (isSSH) {
        // Azure DevOps SSH URLs require exactly organization/project/repository.
        if (!/^(?:git@|ssh:\/\/git@)(?:ssh\.dev\.azure\.com|vs-ssh\.visualstudio\.com)(?::|\/)v3\/[^/?#]+\/[^/?#]+\/[^/?#]+$/i.test(normalized)) {
            return null;
        }
        organization = parsed.organization;
        project = parsed.owner;
        repository = parsed.name;
    } else {
        let https;
        try {
            https = new URL(url);
        } catch {
            return null;
        }

        if (!['http:', 'https:'].includes(https.protocol) ||
            https.password || https.port || https.search || https.hash ||
            (isLegacy && https.username)) {
            return null;
        }

        const parts = https.pathname.split('/').filter(Boolean);

        if (isLegacy) {
            // git-url-parse treats legacy team and DefaultCollection segments
            // as the project, so take the project from the original path.
            if (parts[0]?.toLowerCase() === 'defaultcollection') {
                parts.shift();
            }
            if (parts.length < 2 || parts.length > 4 ||
                parts[parts.length - 2] !== '_git') {
                return null;
            }
            organization = resource.split('.')[0];
            project = parts.length > 2 ? parts[0] : '';
            repository = parts[parts.length - 1];
        } else {
            if (parts.length === 4 && parts[2] === '_git') {
                // Use raw URL segments: git-url-parse has already decoded
                // its fields, and we decode all components below.
                organization = parts[0];
                project = parts[1];
                repository = parts[3];
            } else if (parts.length === 3 && parts[1] === '_git') {
                organization = parts[0];
                repository = parts[2];
            } else {
                return null;
            }
        }
    }

    try {
        [organization, project, repository] =
            [organization, project, repository].map(decodeURIComponent);
    } catch {
        return null;
    }

    repository = repository.replace(/\.git$/i, '');

    if (!organization || !repository ||
        [organization, project, repository].some((part) =>
            part.includes('/') || part === '.' || part === '..')) {
        return null;
    }

    return `https://dev.azure.com/${encodeURIComponent(organization)}` +
        `${project ? '/' + encodeURIComponent(project) : ''}` +
        `/_git/${encodeURIComponent(repository)}`;
}

export function repoUrl(url) {
    const azureUrl = azureDevOpsRepoUrl(url);
    if (azureUrl) {
        return azureUrl;
    }
    try {
        const parsed = gitUrlParse(url);

        if (!supportedSource(parsed)) {
            return null;
        }

        // Self-hosted Bitbucket Server has a different browse URL structure
        // from its clone URLs, so reconstruct it using the known pattern.
        if (isBitbucketServer(parsed)) {
            const browseUrl = bitbucketServerBrowseUrl(parsed);
            if (isValidURL(browseUrl)) {
                return browseUrl;
            }
            return null;
        }

        const parsedUrl = `${protocol(parsed.protocol)}://${parsed.resource}/${parsed.owner}/${parsed.name}`;
        if (!isValidURL(parsedUrl)) {
            return null;
        }
        return parsedUrl;
    } catch {
        return null;
    }
}

export function revisionUrl(url, revision, forPath) {
    const azureUrl = azureDevOpsRepoUrl(url);
    if (azureUrl) {
        if (isSHA(revision)) {
            return forPath
                ? `${azureUrl}?version=GC${encodeURIComponent(revision)}`
                : `${azureUrl}/commit/${encodeURIComponent(revision)}`;
        }
        if (!revision || revision === 'HEAD') {
            return azureUrl;
        }
        if (revision.startsWith('refs/tags/')) {
            return `${azureUrl}?version=GT${encodeURIComponent(revision.slice('refs/tags/'.length))}`;
        }
        // Unqualified refs cannot be distinguished from branches without Git metadata.
        const branch = revision.startsWith('refs/heads/') ? revision.slice('refs/heads/'.length) : revision;
        return `${azureUrl}?version=GB${encodeURIComponent(branch)}`;
    }
    let parsed;
    try {
        parsed = gitUrlParse(url);
    } catch {
        return null;
    }

    if (!supportedSource(parsed)) {
        return null;
    }

    // Bitbucket Server uses /commits/SHA for bare commit links, and /browse[/PATH]?at=REF
    // for branch and path links. The Revision component (revision.tsx) inserts the path
    // segment BEFORE the ?at= query param, so we return only the base browse URL here.
    // When revision is empty or HEAD, omit ?at= so Bitbucket Server uses its default branch.
    if (isBitbucketServer(parsed)) {
        const base = bitbucketServerBrowseUrl(parsed);
        if (isSHA(revision) && !forPath) {
            return `${base}/commits/${revision}`;
        }
        if (!revision || revision === 'HEAD') {
            return `${base}/browse`;
        }
        return `${base}/browse?at=${encodeURIComponent(revision)}`;
    }

    let urlSubPath = isSHA(revision) ? 'commit' : 'tree';

    if (parsed.source === 'bitbucket.org') {
        // The reason for the condition of 'forPath' is that when we build nested path, we need to use 'src'
        urlSubPath = isSHA(revision) && !forPath ? 'commits' : 'src';
    }

    // Gitlab changed the way urls to commit look like
    // Ref: https://docs.gitlab.com/ee/update/deprecations.html#legacy-urls-replaced-or-removed
    if (parsed.source === 'gitlab.com') {
        urlSubPath = '-/' + urlSubPath;
    }

    return `${protocol(parsed.protocol)}://${parsed.resource}/${parsed.owner}/${parsed.name}/${urlSubPath}/${revision || 'HEAD'}`;
}
