<script lang="ts">
	import PathFormatBuilder from '../PathFormatBuilder.svelte';

	/** Test harness: drives outputDir like a settings page would, and
	 *  reports the builder's bound value back to the test. */
	let { value = $bindable(''), initialOutputDir, onInit, onValue }: {
		value?: string;
		initialOutputDir: string;
		onInit: (setOutputDir: (dir: string) => void) => void;
		onValue?: (value: string) => void;
	} = $props();
	let outputDir = $state(initialOutputDir);
	// Read the handler inside the effect body so the prop is tracked
	// reactively (registering it at the top level would capture its
	// initial value, which Svelte warns about). The setter mutates the
	// local outputDir, which Svelte 5 allows.
	$effect(() => {
		onInit((dir) => (outputDir = dir));
	});
	$effect(() => {
		onValue?.(value);
	});
</script>

<PathFormatBuilder bind:value {outputDir} />
