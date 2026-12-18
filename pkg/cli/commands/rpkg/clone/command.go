// Copyright 2022,2026 The kpt Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package clone

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/kptdev/kpt/pkg/lib/errors"
	"github.com/kptdev/kpt/pkg/lib/util/parse"
	porchapi "github.com/kptdev/porch/api/porch"
	porchapiv1alpha1 "github.com/kptdev/porch/api/porch/v1alpha1"
	cliutils "github.com/kptdev/porch/internal/cliutils"
	"github.com/kptdev/porch/pkg/cli/commands/rpkg/docs"
	rpkgutil "github.com/kptdev/porch/pkg/cli/commands/rpkg/util"
	pkgerrors "github.com/pkg/errors"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	command = "cmdrpkgclone"
)

func NewCommand(ctx context.Context, rcg *genericclioptions.ConfigFlags) *cobra.Command {
	v1 := newRunner(ctx, rcg)
	v2 := newV1Alpha2Runner(ctx, rcg)
	cliutils.WrapVersionDispatch(v1.Command, v2.preRunE, v2.runE)
	return v1.Command
}

func newRunner(ctx context.Context, rcg *genericclioptions.ConfigFlags) *runner {
	r := &runner{
		ctx: ctx,
		cfg: rcg,
	}
	c := &cobra.Command{
		Use:     "clone SOURCE_PACKAGE NAME",
		Short:   docs.CloneShort,
		Long:    docs.CloneShort + "\n" + docs.CloneLong,
		Example: docs.CloneExamples,
		PreRunE: r.preRunE,
		RunE:    r.runE,
		Hidden:  cliutils.HidePorchCommands,
	}
	r.Command = c

	c.Flags().StringVar(&r.directory, "directory", "", "Directory within the repository where the upstream package is located.")
	c.Flags().StringVar(&r.ref, "ref", "", "Branch in the repository where the upstream package is located.")
	c.Flags().StringVar(&r.repository, "repository", "", "Repository to which package will be cloned (downstream repository).")
	c.Flags().StringVar(&r.workspace, "workspace", "v1", "Workspace name of the downstream package.")
	c.Flags().StringVar(&r.secretRef, "secret-ref", "", "Name of the secret for basic authentication with upstream (git-only).")
	c.Flags().StringVar(&r.subpackageDir, "subpackage-dir", "", "Location of the subdirectory into which to clone the upstream package as an independent subpackage.")

	return r
}

type runner struct {
	ctx     context.Context
	cfg     *genericclioptions.ConfigFlags
	client  client.Client
	Command *cobra.Command

	clone porchapiv1alpha1.PackageCloneTaskSpec

	// Flags
	directory     string
	ref           string
	repository    string // Target repository
	workspace     string // Target workspaceName
	target        string // Target package name
	secretRef     string
	subpackageDir string
}

func (r *runner) preRunE(_ *cobra.Command, args []string) error {
	const op errors.Op = command + ".preRunE"
	client, err := cliutils.CreateClientWithFlags(r.cfg)
	if err != nil {
		return errors.E(op, err)
	}
	r.client = client

	if len(args) < 2 {
		return errors.E(op, fmt.Errorf("SOURCE_PACKAGE and NAME are required positional arguments; %d provided", len(args)))
	}

	if r.subpackageDir == "" {
		if r.repository == "" {
			return errors.E(op, fmt.Errorf("--repository is required to specify downstream repository"))
		}

		if r.workspace == "" {
			return errors.E(op, fmt.Errorf("--workspace is required to specify downstream workspace name"))
		}

	} else {
		if err = porchapi.IsValidSubpackageDir(r.subpackageDir); err != nil {
			return errors.E(op, pkgerrors.Wrapf(err, "invalid --subpackage-dir %q", r.subpackageDir))
		}

		r.clone.SubpackageDir = r.subpackageDir

		if r.Command.Flags().Changed("repository") {
			return errors.E(op, fmt.Errorf("--repository may not be specified on subpackage clones"))
		}

		if r.Command.Flags().Changed("workspace") {
			return errors.E(op, fmt.Errorf("--workspace may not be specified on subpackage clones"))
		}

		r.workspace = ""
	}

	source := args[0]
	target := args[1]

	switch {
	case strings.HasPrefix(source, "oci://"):
		r.clone.Upstream.Type = porchapiv1alpha1.RepositoryTypeOCI
		r.clone.Upstream.Oci = &porchapiv1alpha1.OciPackage{
			Image: source,
		}

	case strings.Contains(source, "/"):
		if parse.HasGitSuffix(source) { // extra parsing required
			repo, dir, ref, err := parse.URL(source)
			if err != nil {
				return err
			}
			// The kpt parser prefixes directories with the local OS separator.
			dir = filepath.ToSlash(dir)
			// throw error if values set by flags contradict values parsed from SOURCE_PACKAGE
			if r.directory != "" && dir != "" && r.directory != dir {
				return errors.E(op, fmt.Errorf("directory %s specified by --directory contradicts directory %s specified by SOURCE_PACKAGE",
					r.directory, dir))
			}
			if r.ref != "" && ref != "" && r.ref != ref {
				return errors.E(op, fmt.Errorf("ref %s specified by --ref contradicts ref %s specified by SOURCE_PACKAGE",
					r.ref, ref))
			}
			// grab the values parsed from SOURCE_PACKAGE
			if r.directory == "" {
				r.directory = dir
			}
			if r.ref == "" {
				r.ref = ref
			}
			source = repo + ".git" // parse.ParseURL removes the git suffix, we need to add it back
		}
		if r.ref == "" {
			r.ref = "main"
		}
		if r.directory == "" {
			r.directory = "/"
		}
		r.clone.Upstream.Type = porchapiv1alpha1.RepositoryTypeGit
		r.clone.Upstream.Git = &porchapiv1alpha1.GitPackage{
			Repo:      source,
			Ref:       r.ref,
			Directory: r.directory,
			SecretRef: porchapiv1alpha1.SecretRef{
				Name: r.secretRef,
			},
		}

	default:
		r.clone.Upstream.UpstreamRef = &porchapiv1alpha1.PackageRevisionRef{
			Name: source,
		}
	}

	r.target = target
	return nil
}

func (r *runner) runE(cmd *cobra.Command, _ []string) error {
	if r.subpackageDir == "" {
		return r.runPackageClone(cmd)
	} else {
		return r.runSubpackageClone(cmd)
	}
}

func (r *runner) runPackageClone(cmd *cobra.Command) error {
	const op errors.Op = command + ".runE"

	pr := &porchapiv1alpha1.PackageRevision{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PackageRevision",
			APIVersion: porchapiv1alpha1.SchemeGroupVersion.Identifier(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: rpkgutil.EnsureNamespace(r.cfg),
		},
		Spec: porchapiv1alpha1.PackageRevisionSpec{
			PackageName:    r.target,
			WorkspaceName:  r.workspace,
			RepositoryName: r.repository,
			Tasks: []porchapiv1alpha1.Task{
				{
					Type:  porchapiv1alpha1.TaskTypeClone,
					Clone: &r.clone,
				},
			},
		},
	}
	if err := r.client.Create(r.ctx, pr); err != nil {
		return errors.E(op, err)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "%s created\n", pr.Name)
	return nil
}

func (r *runner) runSubpackageClone(cmd *cobra.Command) error {
	const op errors.Op = command + ".runE"

	parentPR := &porchapiv1alpha1.PackageRevision{}
	err := r.client.Get(r.ctx, types.NamespacedName{
		Name:      r.target,
		Namespace: rpkgutil.EnsureNamespace(r.cfg),
	}, parentPR)
	if err != nil {
		return errors.E(op, err)
	}

	if parentPR.Spec.Lifecycle != porchapiv1alpha1.PackageRevisionLifecycleDraft {
		return errors.E(op, fmt.Errorf("to clone an independent subpackage, its parent package must be in state draft, not %q", parentPR.Spec.Lifecycle))
	}

	if len(parentPR.Spec.Tasks) != 1 {
		return errors.E(op, fmt.Errorf("to clone an independent subpackage, parent package revision %q must have exactly 1 existing task (found %d)", parentPR.Name, len(parentPR.Spec.Tasks)))
	}

	parentPR.Spec.Tasks = append(parentPR.Spec.Tasks, porchapiv1alpha1.Task{
		Type:  porchapiv1alpha1.TaskTypeClone,
		Clone: &r.clone,
	})

	if err = r.client.Update(r.ctx, parentPR); err != nil {
		return errors.E(op, err)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "subpackage cloned into directory %q in package revision %q\n", r.subpackageDir, parentPR.Name)
	return nil
}
